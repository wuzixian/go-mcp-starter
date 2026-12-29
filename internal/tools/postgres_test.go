package tools_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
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
	onClose func()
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
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

type mockSQLTx struct {
	queryFn    func(ctx context.Context, query string, args ...any) (tools.SQLRows, error)
	onRollback func()
	lastQuery  string
	rolledBack bool
}

func (tx *mockSQLTx) QueryContext(ctx context.Context, query string, args ...any) (tools.SQLRows, error) {
	tx.lastQuery = query
	return tx.queryFn(ctx, query, args...)
}

func (tx *mockSQLTx) Rollback() error {
	tx.rolledBack = true
	if tx.onRollback != nil {
		tx.onRollback()
	}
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
		{
			name: "explain analyze and verbose select",
			sql:  "EXPLAIN ANALYZE VERBOSE SELECT id FROM users",
		},
		{
			name: "blocked function name used as column or string literal not function call",
			sql:  "SELECT pg_read_file, 'pg_read_file()' AS doc FROM audit_log",
		},
		{
			name: "positional parameter dollar syntax",
			sql:  "SELECT id FROM users WHERE id = $1",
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
		{
			name:    "non-ASCII dollar-quote tag lexer differential injection",
			sql:     "SELECT $é$'$é$; DELETE FROM users --'",
			wantSub: "multiple SQL statements",
		},
		{
			name:    "non-ASCII greek dollar-quote tag injection",
			sql:     "SELECT $α$'$α$; DROP TABLE users --'",
			wantSub: "multiple SQL statements",
		},
		{
			name:    "forbidden pg_read_file function",
			sql:     "SELECT pg_read_file('/etc/passwd')",
			wantSub: "pg_read_file",
		},
		{
			name:    "forbidden pg_read_file with double-quoted identifier",
			sql:     `SELECT "pg_read_file"('/etc/passwd')`,
			wantSub: "pg_read_file",
		},
		{
			name:    "forbidden pg_read_file schema-qualified with comment before paren",
			sql:     "SELECT pg_catalog.pg_read_file /* bypass */ ('/etc/passwd')",
			wantSub: "pg_read_file",
		},
		{
			name:    "unicode-escaped identifier evasion",
			sql:     `SELECT U&"pg_read\005ffile"('/etc/passwd')`,
			wantSub: "unicode-escaped identifiers",
		},
		{
			name:    "forbidden dblink_exec function",
			sql:     "SELECT dblink_exec('host=127.0.0.1', 'DROP TABLE users')",
			wantSub: "dblink_exec",
		},
		{
			name:    "forbidden lo_import function",
			sql:     "SELECT lo_import('/etc/passwd')",
			wantSub: "lo_import",
		},
		{
			name:    "forbidden pg_terminate_backend function",
			sql:     "SELECT pg_terminate_backend(12345)",
			wantSub: "pg_terminate_backend",
		},
		{
			name:    "forbidden query_to_xml dynamic SQL bypass",
			sql:     "SELECT query_to_xml('SELECT pg_read_file(''/etc/passwd'')', false, true, '')",
			wantSub: "query_to_xml",
		},
		{
			name:    "forbidden set_config function",
			sql:     "SELECT set_config('log_statement', 'none', false)",
			wantSub: "set_config",
		},
		{
			name:    "forbidden advisory lock function",
			sql:     "SELECT pg_advisory_lock(1)",
			wantSub: "pg_advisory_lock",
		},
		{
			name:    "EXPLAIN EXECUTE with SELECT argument",
			sql:     "EXPLAIN EXECUTE dangerous_stmt((SELECT 1))",
			wantSub: "EXPLAIN query must target a SELECT or WITH",
		},
		{
			name:    "EXPLAIN DECLARE cursor",
			sql:     "EXPLAIN DECLARE c CURSOR FOR SELECT 1",
			wantSub: "EXPLAIN query must target a SELECT or WITH",
		},
		{
			name:    "SELECT FOR SHARE row locking",
			sql:     "SELECT * FROM users FOR SHARE",
			wantSub: "FOR SHARE",
		},
		{
			name:    "SELECT FOR KEY SHARE row locking",
			sql:     "SELECT * FROM users FOR KEY SHARE",
			wantSub: "FOR SHARE",
		},
		{
			name:    "NUL byte in SQL",
			sql:     "SELECT 1\x00",
			wantSub: "NUL bytes",
		},
		{
			name:    "SQL exceeding MaxSQLBytes",
			sql:     "SELECT '" + strings.Repeat("a", tools.MaxSQLBytes) + "'",
			wantSub: "maximum allowed length",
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

	t.Run("cancels query context before rows.Close while keeping txCtx alive for Rollback", func(t *testing.T) {
		var (
			closeCalled        bool
			rollbackCalled     bool
			queryCtxAtClose    error
			txCtxAtClose       error
			txCtxAtRollback    error
			closeBeforeRollbak bool
		)

		pgTool := tools.NewPostgresTool(tools.PostgresConfig{
			DB: &mockSQLDB{
				beginFn: func(txCtx context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
					return &mockSQLTx{
						onRollback: func() {
							rollbackCalled = true
							txCtxAtRollback = txCtx.Err()
							closeBeforeRollbak = closeCalled
						},
						queryFn: func(queryCtx context.Context, _ string, _ ...any) (tools.SQLRows, error) {
							return &mockSQLRows{
								cols: []string{"n"},
								data: [][]any{{1}, {2}, {3}, {4}},
								onClose: func() {
									closeCalled = true
									queryCtxAtClose = queryCtx.Err()
									txCtxAtClose = txCtx.Err()
								},
							}, nil
						},
					}, nil
				},
			},
			MaxRows:      2,
			QueryTimeout: 5 * time.Second,
		})

		out, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{
			SQL: "SELECT n FROM big_table",
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if !out.Truncated || out.RowCount != 2 {
			t.Fatalf("got RowCount=%d Truncated=%v, want 2/true", out.RowCount, out.Truncated)
		}
		if !closeCalled || !rollbackCalled {
			t.Fatalf("closeCalled=%v rollbackCalled=%v, want both true", closeCalled, rollbackCalled)
		}
		if !closeBeforeRollbak {
			t.Fatal("expected rows.Close() to execute before tx.Rollback()")
		}
		if !errors.Is(queryCtxAtClose, context.Canceled) {
			t.Fatalf("queryCtx.Err() inside rows.Close() = %v, want context.Canceled", queryCtxAtClose)
		}
		if txCtxAtClose != nil {
			t.Fatalf("txCtx.Err() inside rows.Close() = %v, want nil", txCtxAtClose)
		}
		if txCtxAtRollback != nil {
			t.Fatalf("txCtx.Err() inside tx.Rollback() = %v, want nil so rollback succeeds cleanly", txCtxAtRollback)
		}
	})

	t.Run("does not mask rows.Err or scan error with early query cancel", func(t *testing.T) {
		iterErr := errors.New("stream checksum failed")
		var queryCtxAtClose error
		var txCtxAtRollback error

		pgTool := tools.NewPostgresTool(tools.PostgresConfig{
			DB: &mockSQLDB{
				beginFn: func(txCtx context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
					return &mockSQLTx{
						onRollback: func() { txCtxAtRollback = txCtx.Err() },
						queryFn: func(queryCtx context.Context, _ string, _ ...any) (tools.SQLRows, error) {
							return &mockSQLRows{
								cols:    []string{"n"},
								data:    [][]any{{1}, {2}, {3}},
								iterErr: iterErr,
								onClose: func() { queryCtxAtClose = queryCtx.Err() },
							}, nil
						},
					}, nil
				},
			},
			MaxRows:      2,
			QueryTimeout: 5 * time.Second,
		})

		_, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{SQL: "SELECT n FROM t"})
		if !errors.Is(err, iterErr) {
			t.Fatalf("err = %v, want %v", err, iterErr)
		}
		if !errors.Is(queryCtxAtClose, context.Canceled) {
			t.Fatalf("queryCtxAtClose = %v, want context.Canceled", queryCtxAtClose)
		}
		if txCtxAtRollback != nil {
			t.Fatalf("txCtxAtRollback = %v, want nil", txCtxAtRollback)
		}
	})
}

func TestPostgresToolResultByteCap(t *testing.T) {
	t.Run("truncates single oversized first row without OOM", func(t *testing.T) {
		var queryCtxAtClose error
		var txCtxAtRollback error

		pgTool := tools.NewPostgresTool(tools.PostgresConfig{
			DB: &mockSQLDB{
				beginFn: func(txCtx context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
					return &mockSQLTx{
						onRollback: func() { txCtxAtRollback = txCtx.Err() },
						queryFn: func(queryCtx context.Context, _ string, _ ...any) (tools.SQLRows, error) {
							return &mockSQLRows{
								cols: []string{"blob"},
								data: [][]any{
									{strings.Repeat("x", 1024)},
									{"small"},
								},
								onClose: func() { queryCtxAtClose = queryCtx.Err() },
							}, nil
						},
					}, nil
				},
			},
			MaxRows:        10,
			MaxResultBytes: 256,
			QueryTimeout:   5 * time.Second,
		})

		out, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{SQL: "SELECT blob FROM docs"})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if !out.Truncated || out.RowCount != 0 || len(out.Rows) != 0 {
			t.Fatalf("got RowCount=%d len=%d Truncated=%v, want 0/0/true", out.RowCount, len(out.Rows), out.Truncated)
		}
		if !errors.Is(queryCtxAtClose, context.Canceled) {
			t.Fatalf("queryCtxAtClose = %v, want context.Canceled", queryCtxAtClose)
		}
		if txCtxAtRollback != nil {
			t.Fatalf("txCtxAtRollback = %v, want nil", txCtxAtRollback)
		}
	})

	t.Run("truncates cumulatively across rows and accounts for non-UTF8 base64 expansion", func(t *testing.T) {
		// 90 bytes of invalid UTF-8 expands to 120 base64 bytes (+ overhead) in JSON.
		binaryPayload := bytes.Repeat([]byte{0xff, 0xfe, 0xfd}, 30)
		pgTool := tools.NewPostgresTool(tools.PostgresConfig{
			DB: &mockSQLDB{
				beginFn: func(_ context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
					return &mockSQLTx{
						queryFn: func(_ context.Context, _ string, _ ...any) (tools.SQLRows, error) {
							return &mockSQLRows{
								cols: []string{"bin"},
								data: [][]any{
									{binaryPayload},
									{binaryPayload},
									{binaryPayload},
								},
							}, nil
						},
					}, nil
				},
			},
			MaxRows:        10,
			MaxResultBytes: 280,
			QueryTimeout:   5 * time.Second,
		})

		out, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{SQL: "SELECT bin FROM blobs"})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if !out.Truncated || out.RowCount != 2 {
			t.Fatalf("got RowCount=%d Truncated=%v, want 2/true", out.RowCount, out.Truncated)
		}
	})

	t.Run("default 4 MiB cap truncates multi-megabyte column safely", func(t *testing.T) {
		chunk := strings.Repeat("a", 2<<20) // 2 MiB per row
		pgTool := tools.NewPostgresTool(tools.PostgresConfig{
			DB: &mockSQLDB{
				beginFn: func(_ context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
					return &mockSQLTx{
						queryFn: func(_ context.Context, _ string, _ ...any) (tools.SQLRows, error) {
							return &mockSQLRows{
								cols: []string{"payload"},
								data: [][]any{
									{chunk},
									{chunk},
									{chunk},
								},
							}, nil
						},
					}, nil
				},
			},
			MaxRows:      10,
			QueryTimeout: 5 * time.Second,
		})

		out, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{SQL: "SELECT payload FROM big"})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if !out.Truncated || out.RowCount != 1 {
			t.Fatalf("got RowCount=%d Truncated=%v, want 1/true (2nd 2MiB row + framing exceeds 4MiB cap)", out.RowCount, out.Truncated)
		}
	})
}

func TestOpenPostgresDBValidation(t *testing.T) {
	t.Run("rejects empty DSN", func(t *testing.T) {
		if _, err := tools.OpenPostgresDB("   "); err == nil {
			t.Fatal("expected error for empty DSN")
		}
	})

	t.Run("rejects simple_protocol in URL and key-value DSN formats", func(t *testing.T) {
		for _, dsn := range []string{
			"postgres://user:pass@127.0.0.1:5432/db?sslmode=disable&default_query_exec_mode=simple_protocol",
			"host=127.0.0.1 port=5432 user=user password=pass dbname=db default_query_exec_mode=simple_protocol",
		} {
			db, err := tools.OpenPostgresDB(dsn)
			if db != nil {
				_ = db.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "simple_protocol") {
				t.Fatalf("OpenPostgresDB(%q) err = %v, want simple_protocol rejection", dsn, err)
			}
		}
	})

	t.Run("rejects disabling standard_conforming_strings via param or options", func(t *testing.T) {
		for _, dsn := range []string{
			"postgres://user:pass@127.0.0.1:5432/db?standard_conforming_strings=off",
			"host=127.0.0.1 dbname=db standard_conforming_strings=false",
			"postgres://user:pass@127.0.0.1:5432/db?options=-c%20standard_conforming_strings%3Doff",
			"host=127.0.0.1 dbname=db options='-c standard_conforming_strings=off'",
		} {
			db, err := tools.OpenPostgresDB(dsn)
			if db != nil {
				_ = db.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "standard_conforming_strings") {
				t.Fatalf("OpenPostgresDB(%q) err = %v, want standard_conforming_strings rejection", dsn, err)
			}
		}
	})

	t.Run("sanitizes invalid DSN parse error without leaking credentials", func(t *testing.T) {
		const secret = "ultra_secret_pg_password_987"
		db, err := tools.OpenPostgresDB("postgres://admin:" + secret + "@127.0.0.1:notaport/db")
		if db != nil {
			_ = db.Close()
		}
		if err == nil {
			t.Fatal("expected parse error for invalid port")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("OpenPostgresDB error leaked password: %v", err)
		}
	})

	t.Run("accepts valid extended-protocol DSN", func(t *testing.T) {
		db, err := tools.OpenPostgresDB("postgres://mcp_readonly:pass@127.0.0.1:5432/demo_shop?sslmode=disable")
		if err != nil {
			t.Fatalf("OpenPostgresDB failed: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close failed: %v", err)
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

func TestPostgresToolNormalizesSpecialFloatsAndRespectsPreCanceledCtx(t *testing.T) {
	t.Run("normalizes NaN and Inf floats to JSON-safe strings", func(t *testing.T) {
		rows := &mockSQLRows{
			cols: []string{"nan64", "posinf64", "neginf64", "nan32"},
			data: [][]any{
				{math.NaN(), math.Inf(1), math.Inf(-1), float32(math.NaN())},
			},
		}
		pgTool := tools.NewPostgresTool(tools.PostgresConfig{
			DB: &mockSQLDB{
				beginFn: func(_ context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
					return &mockSQLTx{
						queryFn: func(_ context.Context, _ string, _ ...any) (tools.SQLRows, error) {
							return rows, nil
						},
					}, nil
				},
			},
		})

		out, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{
			SQL: "SELECT 'NaN'::float8, 'Infinity'::float8, '-Infinity'::float8, 'NaN'::float4",
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if _, err := json.Marshal(out); err != nil {
			t.Fatalf("output failed JSON marshaling: %v", err)
		}
		row := out.Rows[0]
		if row["nan64"] != "NaN" || row["posinf64"] != "Infinity" || row["neginf64"] != "-Infinity" || row["nan32"] != "NaN" {
			t.Fatalf("unexpected normalized float values: %#v", row)
		}
	})

	t.Run("skips BeginTx when caller context is already canceled", func(t *testing.T) {
		db := &mockSQLDB{
			beginFn: func(_ context.Context, _ *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
				t.Fatal("BeginTx must not be called when ctx is already canceled")
				return nil, nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		pgTool := tools.NewPostgresTool(tools.PostgresConfig{DB: db})
		_, err := pgTool.Execute(ctx, tools.QueryPostgresInput{SQL: "SELECT 1"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	})

	t.Run("logs warning on SQL rejection without leaking raw SQL", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		pgTool := tools.NewPostgresTool(tools.PostgresConfig{
			DB:     &mockSQLDB{},
			Logger: logger,
		})

		_, err := pgTool.Execute(context.Background(), tools.QueryPostgresInput{
			SQL: "DELETE FROM secrets WHERE api_key = 'never_log_this_literal'",
		})
		if err == nil {
			t.Fatal("expected SQL validation error")
		}
		rawLog := buf.String()
		if !strings.Contains(rawLog, `"level":"WARN"`) {
			t.Fatalf("expected WARN log entry, got: %s", rawLog)
		}
		if strings.Contains(rawLog, "never_log_this_literal") {
			t.Fatalf("rejection log leaked raw SQL literal: %s", rawLog)
		}
	})
}
