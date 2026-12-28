package tools_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wuzixian/go-mcp-starter/internal/tools"
)

type mockSQLRows struct {
	cols    []string
	data    [][]any
	idx     int
	iterErr error
	closed  bool
	scanErr error
}

func (r *mockSQLRows) Columns() ([]string, error) {
	return r.cols, nil
}

func (r *mockSQLRows) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}

func (r *mockSQLRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	row := r.data[r.idx-1]
	for i := range dest {
		ptr, ok := dest[i].(*any)
		if !ok {
			return errors.New("expected *any scan destination")
		}
		*ptr = row[i]
	}
	return nil
}

func (r *mockSQLRows) Err() error {
	return r.iterErr
}

func (r *mockSQLRows) Close() error {
	r.closed = true
	return nil
}

type mockSQLTx struct {
	queryFn    func(ctx context.Context, query string, args ...any) (tools.SQLRows, error)
	lastQuery  string
	rolledBack bool
}

func (tx *mockSQLTx) QueryContext(ctx context.Context, query string, args ...any) (tools.SQLRows, error) {
	tx.lastQuery = query
	return tx.queryFn(ctx, query, args...)
}

func (tx *mockSQLTx) Rollback() error {
	tx.rolledBack = true
	return nil
}

type mockSQLDB struct {
	beginFn    func(ctx context.Context, opts *sql.TxOptions) (tools.SQLReadOnlyTx, error)
	lastTxOpts *sql.TxOptions
	beginCalls int
}

func (db *mockSQLDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
	db.beginCalls++
	if opts != nil {
		cp := *opts
		db.lastTxOpts = &cp
	}
	return db.beginFn(ctx, opts)
}

func TestValidateReadOnlySQLValidQueries(t *testing.T) {
	valid := []struct {
		name string
		sql  string
	}{
		{
			name: "simple select",
			sql:  "SELECT id, name FROM users WHERE active = true",
		},
		{
			name: "select with trailing semicolon and whitespace",
			sql:  "  SELECT 1;  \n",
		},
		{
			name: "leading line and nested block comments",
			sql:  "-- fetch users\n/* outer /* nested */ comment */ SELECT id FROM users; -- trailing",
		},
		{
			name: "with CTE select",
			sql:  "WITH recent AS (SELECT id, created_at FROM orders WHERE total > 100) SELECT * FROM recent ORDER BY id",
		},
		{
			name: "explain select",
			sql:  "EXPLAIN SELECT * FROM users WHERE id = 42",
		},
		{
			name: "explain format json with cte",
			sql:  "EXPLAIN (FORMAT JSON) WITH cte AS (SELECT 1 AS n) SELECT n FROM cte",
		},
		{
			name: "write keywords inside single-quoted string",
			sql:  "SELECT 'DELETE FROM users; DROP TABLE x' AS sample, 'it''s UPDATE' AS escaped",
		},
		{
			name: "write keywords inside postgres escape string",
			sql:  `SELECT E'don\'t DROP TABLE users; DELETE' AS msg`,
		},
		{
			name: "write keywords inside dollar-quoted string",
			sql:  "SELECT $$INSERT INTO t VALUES (1); DROP TABLE t;$$ AS doc, $tag$DELETE FROM x$tag$ AS doc2",
		},
		{
			name: "double-quoted identifier and compound column names",
			sql:  `SELECT "delete", "update", created_at, updated_at, deleted_at FROM audit_log`,
		},
	}

	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			if err := tools.ValidateReadOnlySQL(tc.sql); err != nil {
				t.Fatalf("ValidateReadOnlySQL(%q) returned unexpected error: %v", tc.sql, err)
			}
		})
	}
}

func TestValidateReadOnlySQLRejectedQueries(t *testing.T) {
	rejected := []struct {
		name    string
		sql     string
		wantSub string
	}{
		{
			name:    "empty string",
			sql:     "   ",
			wantSub: "empty",
		},
		{
			name:    "comments only",
			sql:     "-- just a comment\n/* another comment */",
			wantSub: "empty",
		},
		{
			name:    "multi-statement select",
			sql:     "SELECT 1; SELECT 2",
			wantSub: "multiple SQL statements",
		},
		{
			name:    "multi-statement drop injection",
			sql:     "SELECT 1; DROP TABLE users",
			wantSub: "multiple SQL statements",
		},
		{
			name:    "double trailing semicolon",
			sql:     "SELECT 1;;",
			wantSub: "multiple SQL statements",
		},
		{
			name:    "leading semicolon",
			sql:     "; SELECT 1",
			wantSub: "multiple SQL statements",
		},
		{
			name:    "escaped backslash ending E-string before semicolon injection",
			sql:     `SELECT E'\\'; DROP TABLE users`,
			wantSub: "multiple SQL statements",
		},
		{
			name:    "comment bypass hiding delete",
			sql:     "/* SELECT */ DELETE FROM users",
			wantSub: "DELETE",
		},
		{
			name:    "line comment bypass hiding update",
			sql:     "-- SELECT 1\nUPDATE users SET role = 'admin'",
			wantSub: "UPDATE",
		},
		{
			name:    "comment between statements",
			sql:     "SELECT 1 /* ; */ ; DELETE FROM users",
			wantSub: "multiple SQL statements",
		},
		{
			name:    "unterminated block comment",
			sql:     "/* unclosed SELECT 1",
			wantSub: "unterminated block comment",
		},
		{
			name:    "unterminated nested block comment",
			sql:     "/* outer /* inner */ SELECT 1",
			wantSub: "unterminated block comment",
		},
		{
			name:    "unterminated string literal",
			sql:     "SELECT 'unterminated",
			wantSub: "unterminated string literal",
		},
		{
			name:    "unterminated dollar-quoted string",
			sql:     "SELECT $$unterminated",
			wantSub: "unterminated dollar-quoted string",
		},
		{
			name:    "CTE containing DELETE",
			sql:     "WITH gone AS (DELETE FROM users RETURNING *) SELECT * FROM gone",
			wantSub: "DELETE",
		},
		{
			name:    "CTE containing INSERT",
			sql:     "WITH ins AS (INSERT INTO logs(msg) VALUES ('x') RETURNING *) SELECT * FROM ins",
			wantSub: "INSERT",
		},
		{
			name:    "CTE containing UPDATE",
			sql:     "WITH upd AS (UPDATE users SET active = false RETURNING *) SELECT * FROM upd",
			wantSub: "UPDATE",
		},
		{
			name:    "CTE with MERGE",
			sql:     "WITH src AS (SELECT 1 AS id) MERGE INTO t USING src ON t.id = src.id WHEN MATCHED THEN DELETE",
			wantSub: "MERGE",
		},
		{
			name:    "EXPLAIN DELETE",
			sql:     "EXPLAIN DELETE FROM users",
			wantSub: "DELETE",
		},
		{
			name:    "SELECT INTO table creation",
			sql:     "SELECT * INTO temp_copy FROM users",
			wantSub: "INTO",
		},
		{
			name:    "INSERT statement",
			sql:     "INSERT INTO users(name) VALUES ('alice')",
			wantSub: "INSERT",
		},
		{
			name:    "UPDATE statement",
			sql:     "UPDATE users SET name = 'bob'",
			wantSub: "UPDATE",
		},
		{
			name:    "DELETE statement",
			sql:     "DELETE FROM users",
			wantSub: "DELETE",
		},
		{
			name:    "DROP statement",
			sql:     "DROP TABLE users",
			wantSub: "DROP",
		},
		{
			name:    "ALTER statement",
			sql:     "ALTER TABLE users ADD COLUMN x int",
			wantSub: "ALTER",
		},
		{
			name:    "CREATE statement",
			sql:     "CREATE TABLE hack (id int)",
			wantSub: "CREATE",
		},
		{
			name:    "TRUNCATE statement",
			sql:     "TRUNCATE TABLE users",
			wantSub: "TRUNCATE",
		},
		{
			name:    "GRANT statement",
			sql:     "GRANT ALL ON users TO public",
			wantSub: "GRANT",
		},
		{
			name:    "REVOKE statement",
			sql:     "REVOKE ALL ON users FROM public",
			wantSub: "REVOKE",
		},
		{
			name:    "COPY statement",
			sql:     "COPY users TO '/tmp/dump.csv'",
			wantSub: "COPY",
		},
		{
			name:    "CALL statement",
			sql:     "CALL dangerous_proc()",
			wantSub: "CALL",
		},
		{
			name:    "DO block",
			sql:     "DO $$ BEGIN PERFORM 1; END $$",
			wantSub: "DO",
		},
		{
			name:    "MERGE statement",
			sql:     "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET v = 1",
			wantSub: "MERGE",
		},
		{
			name:    "WITH without SELECT",
			sql:     "WITH x AS (VALUES (1)) TABLE x",
			wantSub: "WITH query must contain a SELECT",
		},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			err := tools.ValidateReadOnlySQL(tc.sql)
			if err == nil {
				t.Fatalf("ValidateReadOnlySQL(%q) succeeded, expected error containing %q", tc.sql, tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestPostgresToolExecuteReadOnlyTxAndValues(t *testing.T) {
	createdAt := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	rows := &mockSQLRows{
		cols: []string{"id", "name", "payload", "created_at", "note", "id"},
		data: [][]any{
			{int64(1), "alice", []byte("utf8-text"), createdAt, nil, int64(100)},
		},
	}
	tx := &mockSQLTx{
		queryFn: func(_ context.Context, _ string, _ ...any) (tools.SQLRows, error) {
			return rows, nil
		},
	}
	db := &mockSQLDB{
		beginFn: func(_ context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
			return tx, nil
		},
	}

	pgTool := tools.NewPostgresTool(tools.PostgresConfig{
		DB:           db,
		MaxRows:      10,
		QueryTimeout: 2 * time.Second,
	})

	out, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{
		SQL: "SELECT id, name, payload, created_at, note, id FROM users",
	})
	if err != nil {
		t.Fatalf("Execute returned unexpected error: %v", err)
	}

	if db.beginCalls != 1 {
		t.Fatalf("BeginTx calls = %d, want 1", db.beginCalls)
	}
	if db.lastTxOpts == nil || !db.lastTxOpts.ReadOnly {
		t.Fatalf("expected sql.TxOptions{ReadOnly: true}, got %+v", db.lastTxOpts)
	}
	if !tx.rolledBack {
		t.Error("expected read-only transaction to be rolled back on exit")
	}
	if !rows.closed {
		t.Error("expected rows to be closed")
	}
	if out.RowCount != 1 || out.Truncated {
		t.Fatalf("RowCount=%d Truncated=%v, want RowCount=1 Truncated=false", out.RowCount, out.Truncated)
	}
	if len(out.Columns) != 6 || out.Columns[5] != "id_2" {
		t.Fatalf("Columns = %v, want deduplicated id_2", out.Columns)
	}
	row := out.Rows[0]
	if row["name"] != "alice" || row["payload"] != "utf8-text" || row["note"] != nil || row["id_2"] != int64(100) {
		t.Fatalf("unexpected row values: %#v", row)
	}
	if row["created_at"] != createdAt.Format(time.RFC3339Nano) {
		t.Errorf("created_at = %v, want %q", row["created_at"], createdAt.Format(time.RFC3339Nano))
	}
}

func TestPostgresToolRowTruncation(t *testing.T) {
	makeTool := func(serverMax int, totalRows int) *tools.PostgresTool {
		data := make([][]any, totalRows)
		for i := range totalRows {
			data[i] = []any{i + 1}
		}
		return tools.NewPostgresTool(tools.PostgresConfig{
			DB: &mockSQLDB{
				beginFn: func(_ context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
					return &mockSQLTx{
						queryFn: func(_ context.Context, _ string, _ ...any) (tools.SQLRows, error) {
							return &mockSQLRows{cols: []string{"n"}, data: data}, nil
						},
					}, nil
				},
			},
			MaxRows:      serverMax,
			QueryTimeout: 2 * time.Second,
		})
	}

	t.Run("truncates when rows exceed configured MaxRows", func(t *testing.T) {
		out, err := makeTool(3, 5).Execute(context.Background(), tools.QueryPostgresInput{SQL: "SELECT n FROM nums"})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.RowCount != 3 || len(out.Rows) != 3 || !out.Truncated {
			t.Fatalf("got RowCount=%d len=%d Truncated=%v, want 3/3/true", out.RowCount, len(out.Rows), out.Truncated)
		}
	})

	t.Run("not truncated when rows equal configured MaxRows", func(t *testing.T) {
		out, err := makeTool(3, 3).Execute(context.Background(), tools.QueryPostgresInput{SQL: "SELECT n FROM nums"})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.RowCount != 3 || out.Truncated {
			t.Fatalf("got RowCount=%d Truncated=%v, want 3/false", out.RowCount, out.Truncated)
		}
	})

	t.Run("per-call max_rows clamps to server MaxRows and honors smaller limit", func(t *testing.T) {
		out, err := makeTool(5, 10).Execute(context.Background(), tools.QueryPostgresInput{
			SQL:     "SELECT n FROM nums",
			MaxRows: 2,
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.RowCount != 2 || !out.Truncated {
			t.Fatalf("got RowCount=%d Truncated=%v, want 2/true", out.RowCount, out.Truncated)
		}

		// Requesting higher than serverMax (5) is capped at 5.
		out, err = makeTool(5, 10).Execute(context.Background(), tools.QueryPostgresInput{
			SQL:     "SELECT n FROM nums",
			MaxRows: 999,
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.RowCount != 5 || !out.Truncated {
			t.Fatalf("got RowCount=%d Truncated=%v, want 5/true", out.RowCount, out.Truncated)
		}
	})
}

func TestPostgresToolQueryTimeout(t *testing.T) {
	db := &mockSQLDB{
		beginFn: func(_ context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
			return &mockSQLTx{
				queryFn: func(ctx context.Context, _ string, _ ...any) (tools.SQLRows, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}, nil
		},
	}

	pgTool := tools.NewPostgresTool(tools.PostgresConfig{
		DB:           db,
		MaxRows:      10,
		QueryTimeout: 60 * time.Millisecond,
	})

	start := time.Now()
	_, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{
		SQL: "SELECT pg_sleep(10)",
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestPostgresToolRejectsDisallowedSQLBeforeOpeningTx(t *testing.T) {
	db := &mockSQLDB{
		beginFn: func(_ context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
			t.Fatal("BeginTx should not be called for disallowed SQL")
			return nil, nil
		},
	}

	pgTool := tools.NewPostgresTool(tools.PostgresConfig{DB: db})
	_, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{
		SQL: "WITH d AS (DELETE FROM users RETURNING *) SELECT * FROM d",
	})
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if db.beginCalls != 0 {
		t.Fatalf("BeginTx called %d times, want 0", db.beginCalls)
	}
}

// Minimal in-memory database/sql/driver to verify NewSQLDBAdapter forwards ReadOnly TxOptions.
var (
	stubDriverOnce     sync.Once
	stubDriverMu       sync.Mutex
	stubDriverReadOnly bool
)

type stubDriver struct{}
type stubConn struct{}
type stubTx struct{}
type stubRows struct{ done bool }

func (stubDriver) Open(string) (driver.Conn, error) { return &stubConn{}, nil }
func (c *stubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (c *stubConn) Close() error              { return nil }
func (c *stubConn) Begin() (driver.Tx, error) { return &stubTx{}, nil }
func (c *stubConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	stubDriverMu.Lock()
	stubDriverReadOnly = opts.ReadOnly
	stubDriverMu.Unlock()
	return &stubTx{}, nil
}
func (c *stubConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return &stubRows{}, nil
}
func (t *stubTx) Commit() error   { return nil }
func (t *stubTx) Rollback() error { return nil }
func (r *stubRows) Columns() []string {
	return []string{"ok"}
}
func (r *stubRows) Close() error { return nil }
func (r *stubRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(1)
	return nil
}

func TestNewSQLDBAdapterPassesReadOnlyTxOption(t *testing.T) {
	stubDriverOnce.Do(func() {
		sql.Register("mcp_stub_pg", stubDriver{})
	})

	sqlDB, err := sql.Open("mcp_stub_pg", "")
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	stubDriverMu.Lock()
	stubDriverReadOnly = false
	stubDriverMu.Unlock()

	pgTool := tools.NewPostgresTool(tools.PostgresConfig{
		DB:           tools.NewSQLDBAdapter(sqlDB),
		MaxRows:      10,
		QueryTimeout: 2 * time.Second,
	})

	out, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{
		SQL: "SELECT 1 AS ok",
	})
	if err != nil {
		t.Fatalf("Execute through SQLDBAdapter failed: %v", err)
	}
	if out.RowCount != 1 || out.Rows[0]["ok"] != int64(1) {
		t.Fatalf("unexpected output: %+v", out)
	}

	stubDriverMu.Lock()
	gotReadOnly := stubDriverReadOnly
	stubDriverMu.Unlock()
	if !gotReadOnly {
		t.Fatal("expected SQLDBAdapter to forward TxOptions{ReadOnly: true} to database/sql driver")
	}
}
