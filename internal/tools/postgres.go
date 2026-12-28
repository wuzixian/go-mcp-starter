package tools

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// QueryPostgresToolName is the MCP tool name for read-only PostgreSQL queries.
	QueryPostgresToolName = "query_postgres"

	DefaultPGMaxRows      = 100
	MaxPGMaxRows          = 1000
	DefaultPGQueryTimeout = 5 * time.Second
)

// SQLTxBeginner abstracts *sql.DB so query_postgres can be tested without a live PostgreSQL instance.
type SQLTxBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (SQLReadOnlyTx, error)
}

// SQLReadOnlyTx abstracts *sql.Tx for executing read-only queries.
type SQLReadOnlyTx interface {
	QueryContext(ctx context.Context, query string, args ...any) (SQLRows, error)
	Rollback() error
}

// SQLRows abstracts *sql.Rows for iterating and scanning query results.
type SQLRows interface {
	Columns() ([]string, error)
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

type sqlDBAdapter struct {
	db *sql.DB
}

type sqlTxAdapter struct {
	tx *sql.Tx
}

// NewSQLDBAdapter wraps a standard *sql.DB to satisfy SQLTxBeginner.
func NewSQLDBAdapter(db *sql.DB) SQLTxBeginner {
	if db == nil {
		return nil
	}
	return &sqlDBAdapter{db: db}
}

func (a *sqlDBAdapter) BeginTx(ctx context.Context, opts *sql.TxOptions) (SQLReadOnlyTx, error) {
	tx, err := a.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &sqlTxAdapter{tx: tx}, nil
}

func (t *sqlTxAdapter) QueryContext(ctx context.Context, query string, args ...any) (SQLRows, error) {
	return t.tx.QueryContext(ctx, query, args...)
}

func (t *sqlTxAdapter) Rollback() error {
	return t.tx.Rollback()
}

// OpenPostgresDB initializes a PostgreSQL *sql.DB connection pool backed by pgx/v5/stdlib.
// Callers are responsible for calling Close on graceful shutdown.
func OpenPostgresDB(dsn string) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("postgres DSN must not be empty")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres connection pool: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db, nil
}

// PostgresConfig configures the query_postgres MCP tool.
type PostgresConfig struct {
	DB           SQLTxBeginner
	MaxRows      int
	QueryTimeout time.Duration
	Logger       *slog.Logger
}

// QueryPostgresInput defines the input arguments for query_postgres.
type QueryPostgresInput struct {
	SQL     string `json:"sql" jsonschema:"Read-only PostgreSQL query to execute (only SELECT, WITH ... SELECT, or EXPLAIN)"`
	MaxRows int    `json:"max_rows,omitempty" jsonschema:"Optional row limit for this query, capped by server MCP_PG_MAX_ROWS"`
}

// QueryPostgresOutput defines the structured JSON result returned by query_postgres.
type QueryPostgresOutput struct {
	Columns    []string         `json:"columns" jsonschema:"Ordered list of result column names"`
	Rows       []map[string]any `json:"rows" jsonschema:"Result rows keyed by column name"`
	RowCount   int              `json:"row_count" jsonschema:"Number of rows returned"`
	Truncated  bool             `json:"truncated" jsonschema:"True when more rows existed beyond the active row limit"`
	DurationMS int64            `json:"duration_ms" jsonschema:"Query execution duration in milliseconds"`
}

// PostgresTool executes validated read-only PostgreSQL queries inside read-only transactions.
type PostgresTool struct {
	cfg PostgresConfig
}

// NewPostgresTool constructs a PostgresTool with safe defaults applied.
func NewPostgresTool(cfg PostgresConfig) *PostgresTool {
	if cfg.MaxRows <= 0 {
		cfg.MaxRows = DefaultPGMaxRows
	}
	if cfg.MaxRows > MaxPGMaxRows {
		cfg.MaxRows = MaxPGMaxRows
	}
	if cfg.QueryTimeout <= 0 {
		cfg.QueryTimeout = DefaultPGQueryTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &PostgresTool{cfg: cfg}
}

// RegisterPostgresTool registers query_postgres on the provided MCP server.
func RegisterPostgresTool(mcpServer *mcp.Server, cfg PostgresConfig) *PostgresTool {
	tool := NewPostgresTool(cfg)
	destructive := false
	openWorld := false

	mcp.AddTool(
		mcpServer,
		&mcp.Tool{
			Name:  QueryPostgresToolName,
			Title: "Query PostgreSQL",
			Description: "Executes a read-only PostgreSQL query (SELECT, WITH ... SELECT, or EXPLAIN) inside a read-only " +
				"transaction with strict multi-statement/write-keyword blocking, timeout, and row-limit enforcement.",
			Annotations: &mcp.ToolAnnotations{
				Title:           "Query PostgreSQL",
				ReadOnlyHint:    true,
				IdempotentHint:  true,
				DestructiveHint: &destructive,
				OpenWorldHint:   &openWorld,
			},
		},
		tool.Handle,
	)

	return tool
}

// Handle implements the MCP tool handler for query_postgres.
func (p *PostgresTool) Handle(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input QueryPostgresInput,
) (*mcp.CallToolResult, QueryPostgresOutput, error) {
	out, err := p.Execute(ctx, input)
	if err != nil {
		return nil, QueryPostgresOutput{}, err
	}
	return nil, out, nil
}

// Execute validates and runs the read-only SQL query against the configured PostgreSQL database.
func (p *PostgresTool) Execute(ctx context.Context, input QueryPostgresInput) (QueryPostgresOutput, error) {
	if p.cfg.DB == nil {
		return QueryPostgresOutput{}, errors.New("postgres database is not configured")
	}
	if input.MaxRows < 0 {
		return QueryPostgresOutput{}, fmt.Errorf("invalid max_rows %d: must be non-negative", input.MaxRows)
	}

	if err := ValidateReadOnlySQL(input.SQL); err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("read-only SQL validation failed: %w", err)
	}

	limit := p.cfg.MaxRows
	if input.MaxRows > 0 && input.MaxRows < limit {
		limit = input.MaxRows
	}

	queryCtx, cancel := context.WithTimeout(ctx, p.cfg.QueryTimeout)
	defer cancel()

	start := time.Now()

	tx, err := p.cfg.DB.BeginTx(queryCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("begin read-only transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	rows, err := tx.QueryContext(queryCtx, strings.TrimSpace(input.SQL))
	if err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("execute query: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	rawCols, err := rows.Columns()
	if err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("read result columns: %w", err)
	}
	cols := deduplicateColumns(rawCols)

	resultRows := make([]map[string]any, 0)
	truncated := false

	for rows.Next() {
		if len(resultRows) >= limit {
			truncated = true
			break
		}

		values := make([]any, len(cols))
		scanDest := make([]any, len(cols))
		for i := range values {
			scanDest[i] = &values[i]
		}
		if err := rows.Scan(scanDest...); err != nil {
			return QueryPostgresOutput{}, fmt.Errorf("scan row: %w", err)
		}

		rowMap := make(map[string]any, len(cols))
		for i, col := range cols {
			rowMap[col] = normalizeSQLValue(values[i])
		}
		resultRows = append(resultRows, rowMap)
	}

	if err := rows.Err(); err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("iterate result rows: %w", err)
	}
	if err := queryCtx.Err(); err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("query canceled or timed out: %w", err)
	}

	out := QueryPostgresOutput{
		Columns:    cols,
		Rows:       resultRows,
		RowCount:   len(resultRows),
		Truncated:  truncated,
		DurationMS: time.Since(start).Milliseconds(),
	}

	p.cfg.Logger.DebugContext(ctx, "executed query_postgres",
		slog.String("tool", QueryPostgresToolName),
		slog.Int("row_count", out.RowCount),
		slog.Bool("truncated", out.Truncated),
		slog.Int64("duration_ms", out.DurationMS),
	)

	return out, nil
}

func normalizeSQLValue(v any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case []byte:
		if utf8.Valid(val) {
			return string(val)
		}
		// Copy slice so subsequent row scans cannot mutate prior rows.
		cp := make([]byte, len(val))
		copy(cp, val)
		return cp
	case time.Time:
		return val.UTC().Format(time.RFC3339Nano)
	default:
		return val
	}
}

func deduplicateColumns(cols []string) []string {
	if len(cols) == 0 {
		return []string{}
	}
	seen := make(map[string]int, len(cols))
	out := make([]string, len(cols))
	for i, c := range cols {
		if c == "" {
			c = fmt.Sprintf("col_%d", i+1)
		}
		count := seen[c]
		if count == 0 {
			out[i] = c
			seen[c] = 1
			continue
		}
		for {
			count++
			candidate := fmt.Sprintf("%s_%d", c, count)
			if seen[candidate] == 0 {
				out[i] = candidate
				seen[c] = count
				seen[candidate] = 1
				break
			}
		}
	}
	return out
}

type sqlTokenKind int

const (
	sqlTokWord sqlTokenKind = iota
	sqlTokSemicolon
	sqlTokOther
)

type sqlToken struct {
	kind sqlTokenKind
	text string
}

var forbiddenSQLKeywords = map[string]struct{}{
	"INSERT":   {},
	"UPDATE":   {},
	"DELETE":   {},
	"DROP":     {},
	"ALTER":    {},
	"CREATE":   {},
	"TRUNCATE": {},
	"GRANT":    {},
	"REVOKE":   {},
	"COPY":     {},
	"CALL":     {},
	"DO":       {},
	"MERGE":    {},
	"INTO":     {},
}

// ValidateReadOnlySQL verifies that rawSQL is a single read-only PostgreSQL statement
// (SELECT, WITH ... SELECT, or EXPLAIN) without comments hiding disallowed commands,
// without multi-statement semicolon chaining, and without any write/DDL/DCL keywords
// anywhere in the statement (including inside CTEs).
func ValidateReadOnlySQL(rawSQL string) error {
	tokens, err := tokenizeSQL(rawSQL)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return errors.New("SQL query must not be empty")
	}

	// Reject leading semicolons and any multi-statement chaining; allow at most a single trailing semicolon.
	for i, tok := range tokens {
		if tok.kind == sqlTokSemicolon {
			if i == 0 || i < len(tokens)-1 {
				return errors.New("multiple SQL statements are not allowed")
			}
		}
	}

	first := tokens[0]
	if first.kind != sqlTokWord {
		return errors.New("only SELECT, WITH ... SELECT, and EXPLAIN statements are allowed")
	}

	switch first.text {
	case "SELECT", "WITH", "EXPLAIN":
	default:
		return fmt.Errorf("statement starting with %q is not allowed; only SELECT, WITH ... SELECT, and EXPLAIN are permitted", first.text)
	}

	hasSelect := first.text == "SELECT"
	for _, tok := range tokens {
		if tok.kind != sqlTokWord {
			continue
		}
		if _, forbidden := forbiddenSQLKeywords[tok.text]; forbidden {
			return fmt.Errorf("forbidden write/DDL keyword %q is not allowed", tok.text)
		}
		if tok.text == "SELECT" {
			hasSelect = true
		}
	}

	if first.text == "WITH" && !hasSelect {
		return errors.New("WITH query must contain a SELECT statement")
	}
	if first.text == "EXPLAIN" && !hasSelect {
		return errors.New("EXPLAIN query must target a SELECT statement")
	}

	return nil
}

// tokenizeSQL strips SQL comments (line comments and nested block comments) and
// produces tokens while safely skipping string literals, PostgreSQL dollar-quoted
// strings, and double-quoted identifiers.
func tokenizeSQL(s string) ([]sqlToken, error) {
	var tokens []sqlToken
	n := len(s)
	i := 0

	for i < n {
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}

		// Line comment: -- ... \n
		if s[i] == '-' && i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}

		// Block comment (supports PostgreSQL nested /* /* ... */ */ comments).
		if s[i] == '/' && i+1 < n && s[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if s[i] == '/' && i+1 < n && s[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if s[i] == '*' && i+1 < n && s[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if depth != 0 {
				return nil, errors.New("unterminated block comment")
			}
			continue
		}

		// PostgreSQL escape string literal: E'...' or e'...'
		if (s[i] == 'E' || s[i] == 'e') && i+1 < n && s[i+1] == '\'' {
			nextIdx, err := consumeSingleQuotedString(s, i+1, true)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, sqlToken{kind: sqlTokOther})
			i = nextIdx
			continue
		}

		// Standard single-quoted string literal: '...'
		if s[i] == '\'' {
			nextIdx, err := consumeSingleQuotedString(s, i, false)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, sqlToken{kind: sqlTokOther})
			i = nextIdx
			continue
		}

		// Double-quoted identifier: "..."
		if s[i] == '"' {
			i++
			closed := false
			for i < n {
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, errors.New("unterminated quoted identifier")
			}
			tokens = append(tokens, sqlToken{kind: sqlTokOther})
			continue
		}

		// Dollar-quoted string literal: $$...$$ or $tag$...$tag$
		if s[i] == '$' {
			if tag, tagEnd, ok := matchDollarTag(s, i); ok {
				closeIdx := strings.Index(s[tagEnd:], tag)
				if closeIdx < 0 {
					return nil, errors.New("unterminated dollar-quoted string")
				}
				tokens = append(tokens, sqlToken{kind: sqlTokOther})
				i = tagEnd + closeIdx + len(tag)
				continue
			}
		}

		// Semicolon delimiter
		if s[i] == ';' {
			tokens = append(tokens, sqlToken{kind: sqlTokSemicolon, text: ";"})
			i++
			continue
		}

		// Unquoted keyword or identifier
		if isSQLIdentStart(s[i]) {
			start := i
			i++
			for i < n && isSQLIdentPart(s[i]) {
				i++
			}
			tokens = append(tokens, sqlToken{
				kind: sqlTokWord,
				text: strings.ToUpper(s[start:i]),
			})
			continue
		}

		// Any other character (digits, operators, parentheses, commas, etc.)
		tokens = append(tokens, sqlToken{kind: sqlTokOther})
		i += size
	}

	return tokens, nil
}

func consumeSingleQuotedString(s string, quotePos int, allowBackslashEscape bool) (int, error) {
	n := len(s)
	i := quotePos + 1
	for i < n {
		if allowBackslashEscape && s[i] == '\\' {
			if i+1 >= n {
				return 0, errors.New("unterminated escape string literal")
			}
			i += 2
			continue
		}
		if s[i] == '\'' {
			if i+1 < n && s[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1, nil
		}
		i++
	}
	return 0, errors.New("unterminated string literal")
}

func matchDollarTag(s string, start int) (tag string, end int, ok bool) {
	n := len(s)
	if start >= n || s[start] != '$' {
		return "", 0, false
	}
	if start+1 < n && s[start+1] == '$' {
		return "$$", start + 2, true
	}
	if start+1 >= n || !isSQLIdentStart(s[start+1]) {
		return "", 0, false
	}
	i := start + 2
	for i < n && isSQLIdentPart(s[i]) && s[i] != '$' {
		i++
	}
	if i < n && s[i] == '$' {
		return s[start : i+1], i + 1, true
	}
	return "", 0, false
}

func isSQLIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isSQLIdentPart(b byte) bool {
	return isSQLIdentStart(b) || (b >= '0' && b <= '9') || b == '$'
}
