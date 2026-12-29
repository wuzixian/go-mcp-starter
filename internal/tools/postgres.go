package tools

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// QueryPostgresToolName is the MCP tool name for read-only PostgreSQL queries.
	QueryPostgresToolName = "query_postgres"

	DefaultPGMaxRows        = 100
	MaxPGMaxRows            = 1000
	DefaultPGMaxResultBytes = int64(4 << 20)  // 4 MiB (4194304 bytes)
	MaxPGMaxResultBytes     = int64(16 << 20) // 16 MiB (16777216 bytes)
	DefaultPGQueryTimeout   = 5 * time.Second
	MaxSQLBytes             = 64 * 1024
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

// OpenPostgresDB parses dsn, blocks protocol modes that could introduce SQL
// lexer differentials (such as simple_protocol or non-standard string escaping),
// and initializes a *sql.DB connection pool backed by pgx/v5/stdlib.
// Callers are responsible for calling Close on graceful shutdown.
func OpenPostgresDB(dsn string) (*sql.DB, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return nil, errors.New("postgres DSN must not be empty")
	}

	connConfig, err := pgx.ParseConfig(trimmed)
	if err != nil {
		return nil, sanitizePGParseConfigError(err)
	}
	// Extended query protocol enforces single-statement execution on the server
	// side as defense-in-depth against lexer differentials.
	if connConfig.DefaultQueryExecMode == pgx.QueryExecModeSimpleProtocol {
		return nil, errors.New("postgres DSN must not use default_query_exec_mode=simple_protocol")
	}
	if err := validatePGRuntimeParams(connConfig.RuntimeParams); err != nil {
		return nil, err
	}

	db := stdlib.OpenDB(*connConfig)
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db, nil
}

func sanitizePGParseConfigError(err error) error {
	var pce *pgconn.ParseConfigError
	if errors.As(err, &pce) {
		if inner := pce.Unwrap(); inner != nil {
			return fmt.Errorf("invalid postgres DSN: %w", inner)
		}
		return errors.New("invalid postgres DSN")
	}
	return fmt.Errorf("invalid postgres DSN: %w", err)
}

func validatePGRuntimeParams(params map[string]string) error {
	for k, v := range params {
		if strings.EqualFold(k, "standard_conforming_strings") && !isPostgresTruthy(v) {
			return errors.New("postgres DSN must not disable standard_conforming_strings")
		}
		if strings.EqualFold(k, "options") && strings.Contains(strings.ToLower(v), "standard_conforming_strings") {
			return errors.New("postgres DSN options must not override standard_conforming_strings")
		}
	}
	return nil
}

func isPostgresTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "true", "1", "yes", "y", "t":
		return true
	default:
		return false
	}
}

// PostgresConfig configures the query_postgres MCP tool.
type PostgresConfig struct {
	DB             SQLTxBeginner
	MaxRows        int
	MaxResultBytes int64
	QueryTimeout   time.Duration
	Logger         *slog.Logger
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
	Truncated  bool             `json:"truncated" jsonschema:"True when results were truncated by the active row limit or result byte limit"`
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
	if cfg.MaxResultBytes <= 0 {
		cfg.MaxResultBytes = DefaultPGMaxResultBytes
	}
	if cfg.MaxResultBytes > MaxPGMaxResultBytes {
		cfg.MaxResultBytes = MaxPGMaxResultBytes
	}
	if cfg.QueryTimeout <= 0 {
		cfg.QueryTimeout = DefaultPGQueryTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &PostgresTool{cfg: cfg}
}

// Config returns the normalized effective configuration for this tool.
func (p *PostgresTool) Config() PostgresConfig {
	return p.cfg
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
				"transaction with strict multi-statement/write-keyword blocking, timeout, row-limit, and result-size enforcement.",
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
	if err := ctx.Err(); err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("query canceled before execution: %w", err)
	}

	if err := ValidateReadOnlySQL(input.SQL); err != nil {
		p.cfg.Logger.WarnContext(ctx, "rejected query_postgres SQL",
			slog.String("tool", QueryPostgresToolName),
			slog.String("reason", err.Error()),
		)
		return QueryPostgresOutput{}, fmt.Errorf("read-only SQL validation failed: %w", err)
	}

	limit := p.cfg.MaxRows
	if input.MaxRows > 0 && input.MaxRows < limit {
		limit = input.MaxRows
	}

	// Keep txCtx separate from queryCtx so canceling queryCtx on truncation
	// aborts remaining row streaming in pgx without canceling tx.Rollback().
	txCtx, txCancel := context.WithTimeout(ctx, p.cfg.QueryTimeout)
	defer txCancel()

	start := time.Now()

	tx, err := p.cfg.DB.BeginTx(txCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("begin read-only transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	queryCtx, queryCancel := context.WithCancel(txCtx)
	defer queryCancel()

	rows, err := tx.QueryContext(queryCtx, strings.TrimSpace(input.SQL))
	if err != nil {
		p.cfg.Logger.WarnContext(ctx, "query_postgres execution failed",
			slog.String("tool", QueryPostgresToolName),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			slog.Any("error", err),
		)
		return QueryPostgresOutput{}, fmt.Errorf("execute query: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	rawCols, err := rows.Columns()
	if err != nil {
		queryCancel()
		return QueryPostgresOutput{}, fmt.Errorf("read result columns: %w", err)
	}
	cols := deduplicateColumns(rawCols)

	resultRows := make([]map[string]any, 0)
	truncated := false
	var totalBytes int64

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
			queryCancel()
			return QueryPostgresOutput{}, fmt.Errorf("scan row: %w", err)
		}

		remaining := p.cfg.MaxResultBytes - totalBytes
		if estimateRawSQLRowMinBytes(cols, values) > remaining {
			truncated = true
			break
		}

		rowMap := make(map[string]any, len(cols))
		var rowBytes int64 = 3 // JSON object braces and comma separator
		exceeded := false
		for i, col := range cols {
			normalized := normalizeSQLValue(values[i])
			entryBytes := int64(len(col)) + 4 + estimateNormalizedSQLValueBytes(normalized)
			if entryBytes > remaining-rowBytes {
				exceeded = true
				break
			}
			rowBytes += entryBytes
			rowMap[col] = normalized
		}
		if exceeded {
			truncated = true
			break
		}

		totalBytes += rowBytes
		resultRows = append(resultRows, rowMap)
	}

	if err := rows.Err(); err != nil {
		queryCancel()
		return QueryPostgresOutput{}, fmt.Errorf("iterate result rows: %w", err)
	}
	if err := queryCtx.Err(); err != nil {
		return QueryPostgresOutput{}, fmt.Errorf("query canceled or timed out: %w", err)
	}

	if truncated {
		// Cancel queryCtx before deferred rows.Close() runs (LIFO) so pgx aborts
		// remaining rows while txCtx stays live for deferred tx.Rollback().
		queryCancel()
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
		slog.Int64("result_bytes", totalBytes),
		slog.Bool("truncated", out.Truncated),
		slog.Int64("duration_ms", out.DurationMS),
	)

	return out, nil
}

// estimateRawSQLRowMinBytes computes a fast lower bound before copying large
// byte slices or strings during normalization.
func estimateRawSQLRowMinBytes(cols []string, values []any) int64 {
	var total int64 = 3
	for i, col := range cols {
		total += int64(len(col)) + 4
		switch v := values[i].(type) {
		case []byte:
			total += int64(len(v)) + 2
		case string:
			total += int64(len(v)) + 2
		case nil:
			total += 4
		default:
			total += 1
		}
	}
	return total
}

func estimateNormalizedSQLValueBytes(v any) int64 {
	switch val := v.(type) {
	case nil:
		return 4
	case string:
		return int64(len(val)) + 2
	case []byte:
		// Non-UTF8 byte slices are base64-encoded by encoding/json.
		return int64(((len(val)+2)/3)*4) + 2
	case bool:
		return 5
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return 24
	default:
		return int64(len(fmt.Sprint(val))) + 2
	}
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
	case float64:
		return normalizeSQLFloat(val)
	case float32:
		if math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
			return normalizeSQLFloat(float64(val))
		}
		return val
	default:
		return val
	}
}

func normalizeSQLFloat(v float64) any {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	default:
		return v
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
	sqlTokQuotedIdent
	sqlTokSemicolon
	sqlTokLParen
	sqlTokRParen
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

// forbiddenSQLFunctions blocks PostgreSQL server-filesystem, large-object, admin,
// advisory-lock, dblink, and dynamic-SQL-execution functions even inside SELECT.
var forbiddenSQLFunctions = map[string]struct{}{
	// Server filesystem access
	"PG_READ_FILE":            {},
	"PG_READ_BINARY_FILE":     {},
	"PG_STAT_FILE":            {},
	"PG_LS_DIR":               {},
	"PG_LS_LOGDIR":            {},
	"PG_LS_WALDIR":            {},
	"PG_LS_ARCHIVE_STATUSDIR": {},
	"PG_LS_TMPDIR":            {},
	"PG_LS_LOGICALSNAPDIR":    {},
	"PG_LS_LOGICALMAPDIR":     {},
	"PG_LS_REPLSLOTDIR":       {},
	"PG_FILE_WRITE":           {},
	"PG_FILE_RENAME":          {},
	"PG_FILE_UNLINK":          {},
	"PG_FILE_SYNC":            {},
	// Large objects
	"LO_IMPORT":     {},
	"LO_EXPORT":     {},
	"LO_FROM_BYTEA": {},
	"LO_PUT":        {},
	"LO_UNLINK":     {},
	"LO_CREATE":     {},
	"LO_OPEN":       {},
	"LO_WRITE":      {},
	"LO_TRUNCATE":   {},
	"LO_TRUNCATE64": {},
	"LOREAD":        {},
	"LOWRITE":       {},
	// Admin, session mutation, and backend control
	"PG_TERMINATE_BACKEND":                   {},
	"PG_CANCEL_BACKEND":                      {},
	"PG_RELOAD_CONF":                         {},
	"PG_ROTATE_LOGFILE":                      {},
	"PG_SWITCH_WAL":                          {},
	"PG_CREATE_RESTORE_POINT":                {},
	"PG_START_BACKUP":                        {},
	"PG_STOP_BACKUP":                         {},
	"PG_BACKUP_START":                        {},
	"PG_BACKUP_STOP":                         {},
	"PG_PROMOTE":                             {},
	"PG_LOG_BACKEND_MEMORY_CONTEXTS":         {},
	"PG_STAT_RESET":                          {},
	"PG_STAT_RESET_SHARED":                   {},
	"PG_STAT_RESET_SINGLE_TABLE_COUNTERS":    {},
	"PG_STAT_RESET_SINGLE_FUNCTION_COUNTERS": {},
	"PG_STAT_STATEMENTS_RESET":               {},
	"SET_CONFIG":                             {},
	// Advisory locks
	"PG_ADVISORY_LOCK":                 {},
	"PG_ADVISORY_LOCK_SHARED":          {},
	"PG_ADVISORY_XACT_LOCK":            {},
	"PG_ADVISORY_XACT_LOCK_SHARED":     {},
	"PG_TRY_ADVISORY_LOCK":             {},
	"PG_TRY_ADVISORY_LOCK_SHARED":      {},
	"PG_TRY_ADVISORY_XACT_LOCK":        {},
	"PG_TRY_ADVISORY_XACT_LOCK_SHARED": {},
	// Remote execution / SSRF via dblink
	"DBLINK":            {},
	"DBLINK_EXEC":       {},
	"DBLINK_CONNECT":    {},
	"DBLINK_CONNECT_U":  {},
	"DBLINK_SEND_QUERY": {},
	"DBLINK_OPEN":       {},
	"DBLINK_FETCH":      {},
	"DBLINK_DISCONNECT": {},
	// Dynamic SQL execution inside string literals
	"QUERY_TO_XML":               {},
	"QUERY_TO_XMLSCHEMA":         {},
	"QUERY_TO_XML_AND_XMLSCHEMA": {},
}

// ValidateReadOnlySQL verifies that rawSQL is a single read-only PostgreSQL statement
// (SELECT, WITH ... SELECT, or EXPLAIN SELECT/WITH) without comments hiding disallowed
// commands, without multi-statement semicolon chaining, without write/DDL/DCL keywords
// or row-locking clauses, and without dangerous server/admin/dynamic-SQL functions.
func ValidateReadOnlySQL(rawSQL string) error {
	if len(rawSQL) > MaxSQLBytes {
		return fmt.Errorf("SQL query exceeds maximum allowed length of %d bytes", MaxSQLBytes)
	}
	if strings.ContainsRune(rawSQL, 0) {
		return errors.New("SQL query must not contain NUL bytes")
	}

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
	for i, tok := range tokens {
		// Check dangerous function calls across both unquoted and double-quoted identifiers.
		if (tok.kind == sqlTokWord || tok.kind == sqlTokQuotedIdent) &&
			i+1 < len(tokens) && tokens[i+1].kind == sqlTokLParen {
			if _, blocked := forbiddenSQLFunctions[tok.text]; blocked {
				return fmt.Errorf("forbidden function %q is not allowed", strings.ToLower(tok.text))
			}
		}

		if tok.kind != sqlTokWord {
			continue
		}
		if _, forbidden := forbiddenSQLKeywords[tok.text]; forbidden {
			return fmt.Errorf("forbidden write/DDL keyword %q is not allowed", tok.text)
		}
		if tok.text == "FOR" && isRowLockingClause(tokens, i) {
			return errors.New("row-locking FOR SHARE/KEY SHARE clauses are not allowed")
		}
		if tok.text == "SELECT" {
			hasSelect = true
		}
	}

	if first.text == "WITH" && !hasSelect {
		return errors.New("WITH query must contain a SELECT statement")
	}
	if first.text == "EXPLAIN" {
		if !hasSelect {
			return errors.New("EXPLAIN query must target a SELECT statement")
		}
		if err := validateExplainTarget(tokens); err != nil {
			return err
		}
	}

	return nil
}

func isRowLockingClause(tokens []sqlToken, forIdx int) bool {
	if forIdx+1 >= len(tokens) || tokens[forIdx+1].kind != sqlTokWord {
		return false
	}
	if tokens[forIdx+1].text == "SHARE" {
		return true
	}
	return tokens[forIdx+1].text == "KEY" &&
		forIdx+2 < len(tokens) &&
		tokens[forIdx+2].kind == sqlTokWord &&
		tokens[forIdx+2].text == "SHARE"
}

// validateExplainTarget ensures the statement immediately following EXPLAIN options
// starts with SELECT or WITH (blocking EXPLAIN EXECUTE / DECLARE etc.).
func validateExplainTarget(tokens []sqlToken) error {
	i := 1
	if i < len(tokens) && tokens[i].kind == sqlTokLParen {
		depth := 1
		i++
		for i < len(tokens) && depth > 0 {
			switch tokens[i].kind {
			case sqlTokLParen:
				depth++
			case sqlTokRParen:
				depth--
			}
			i++
		}
		if depth != 0 {
			return errors.New("unterminated EXPLAIN option list")
		}
	} else {
		for i < len(tokens) && tokens[i].kind == sqlTokWord &&
			(tokens[i].text == "ANALYZE" || tokens[i].text == "ANALYSE" || tokens[i].text == "VERBOSE") {
			i++
		}
	}

	if i >= len(tokens) || tokens[i].kind != sqlTokWord ||
		(tokens[i].text != "SELECT" && tokens[i].text != "WITH") {
		return errors.New("EXPLAIN query must target a SELECT or WITH statement")
	}
	return nil
}

// tokenizeSQL strips SQL comments (line comments and nested block comments) and
// produces tokens aligned with PostgreSQL's lexer rules for whitespace, identifiers,
// string literals, dollar-quoted strings, and double-quoted identifiers.
func tokenizeSQL(s string) ([]sqlToken, error) {
	var tokens []sqlToken
	n := len(s)
	i := 0

	for i < n {
		if isASCIIWhitespace(s[i]) {
			i++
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

		// Reject Unicode-escaped identifiers (U&"...") to prevent function-blocklist evasion.
		if (s[i] == 'U' || s[i] == 'u') && i+2 < n && s[i+1] == '&' && s[i+2] == '"' {
			return nil, errors.New("unicode-escaped identifiers are not allowed")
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
			var ident strings.Builder
			i++
			closed := false
			for i < n {
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						ident.WriteByte('"')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				ident.WriteByte(s[i])
				i++
			}
			if !closed {
				return nil, errors.New("unterminated quoted identifier")
			}
			tokens = append(tokens, sqlToken{
				kind: sqlTokQuotedIdent,
				text: strings.ToUpper(ident.String()),
			})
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

		// Delimiters tracked for multi-statement, EXPLAIN, and function-call checks
		if s[i] == ';' {
			tokens = append(tokens, sqlToken{kind: sqlTokSemicolon, text: ";"})
			i++
			continue
		}
		if s[i] == '(' {
			tokens = append(tokens, sqlToken{kind: sqlTokLParen, text: "("})
			i++
			continue
		}
		if s[i] == ')' {
			tokens = append(tokens, sqlToken{kind: sqlTokRParen, text: ")"})
			i++
			continue
		}

		// Unquoted keyword or identifier (matches PostgreSQL ident_start/ident_cont)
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

		// Any other character (digits, operators, commas, etc.)
		_, size := utf8.DecodeRuneInString(s[i:])
		tokens = append(tokens, sqlToken{kind: sqlTokOther})
		i += size
	}

	return tokens, nil
}

func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return true
	default:
		return false
	}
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

// isSQLIdentStart matches PostgreSQL scan.l ident_start/dolq_start ([A-Za-z_\200-\377]).
func isSQLIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b >= 0x80
}

func isSQLIdentPart(b byte) bool {
	return isSQLIdentStart(b) || (b >= '0' && b <= '9') || b == '$'
}
