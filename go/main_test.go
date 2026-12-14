package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func envFromMap(m map[string]string) func(string) string {
	return func(k string) string {
		return m[k]
	}
}

func TestParseConnConfig(t *testing.T) {
	cfg, err := parseConnConfig(envFromMap(map[string]string{
		"ORACLE_USER":     "scott",
		"ORACLE_PASSWORD": "tiger",
		"ORACLE_HOST":     "db.example.com",
		"ORACLE_PORT":     "1521",
		"ORACLE_SERVICE":  "ORCLPDB1",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig failed: %v", err)
	}
	if cfg.PrefetchRows != defaultPrefetchRows {
		t.Fatalf("expected default PrefetchRows=%d, got %d", defaultPrefetchRows, cfg.PrefetchRows)
	}
	if cfg.PrefetchRowsExplicit {
		t.Fatalf("expected PrefetchRowsExplicit=false")
	}

	// Reject invalid ORACLE_LOB_FETCH
	if _, err := parseConnConfig(envFromMap(map[string]string{
		"ORACLE_DSN":       "oracle://u:p@host:1521/svc",
		"ORACLE_LOB_FETCH": "BAD",
	})); err == nil {
		t.Fatalf("expected error for invalid ORACLE_LOB_FETCH")
	}
}

func TestConfigParsersAndQueryBuilder(t *testing.T) {
	if cols, err := formatColumnList(`id, "MixedCol", name`); err != nil || cols != `"ID", "MixedCol", "NAME"` {
		t.Fatalf("unexpected formatColumnList result: %q, err=%v", cols, err)
	}
	if _, err := formatColumnList("id;drop table x"); err == nil {
		t.Fatalf("expected error for disallowed token in ORACLE_COLUMNS")
	}

	owner, tbl := parseOwnerAndTable(`"SH"."SALES"`)
	if owner != "SH" || tbl != "SALES" {
		t.Fatalf("unexpected parseOwnerAndTable: owner=%q tbl=%q", owner, tbl)
	}
	owner2, tbl2 := parseOwnerAndTable(`"TIMES"`)
	if owner2 != "" || tbl2 != "TIMES" {
		t.Fatalf("unexpected parseOwnerAndTable single: owner=%q tbl=%q", owner2, tbl2)
	}

	if m, err := parseScanMode(envFromMap(map[string]string{})); err != nil || m != "driver" {
		t.Fatalf("expected default scan mode driver, got %q, err=%v", m, err)
	}
	for _, valid := range []string{"driver", "sql", "unbox"} {
		if m, err := parseScanMode(envFromMap(map[string]string{"ORACLE_SCAN_MODE": valid})); err != nil || m != valid {
			t.Fatalf("expected scan mode %q, got %q, err=%v", valid, m, err)
		}
	}
	if _, err := parseScanMode(envFromMap(map[string]string{"ORACLE_SCAN_MODE": "invalid"})); err == nil {
		t.Fatalf("expected error for invalid scan mode")
	}

	if m, err := parsePartitionMode(envFromMap(map[string]string{})); err != nil || m != "none" {
		t.Fatalf("expected default partition mode none, got %q, err=%v", m, err)
	}
	if _, err := parsePartitionMode(envFromMap(map[string]string{"ORACLE_PARTITION_MODE": "bad"})); err == nil {
		t.Fatalf("expected error for invalid partition mode")
	}

	if b, err := parseBoolEnv(envFromMap(map[string]string{"K": "true"}), "K", false); err != nil || !b {
		t.Fatalf("expected true, got %v, err=%v", b, err)
	}
	if _, err := parseBoolEnv(envFromMap(map[string]string{"K": "maybe"}), "K", false); err == nil {
		t.Fatalf("expected error for invalid bool")
	}

	q := buildSelectQuery(`"SH"."SALES"`, `"ID", "AMOUNT"`, 8, 500, true)
	want := `SELECT /*+ PARALLEL(8) */ "ID", "AMOUNT" FROM "SH"."SALES" WHERE ROWID BETWEEN CHARTOROWID(:1) AND CHARTOROWID(:2) FETCH FIRST 500 ROWS ONLY`
	if q != want {
		t.Fatalf("unexpected query:\ngot:  %s\nwant: %s", q, want)
	}
}

type mockConnector struct {
	rowsPerQuery int
	maxQueries   int
	queriesRun   atomic.Int64
	mu           sync.Mutex
	seenArgs     [][]driver.NamedValue
	cancelAfter  context.CancelFunc
}

func (m *mockConnector) Connect(context.Context) (driver.Conn, error) {
	return &mockConn{m: m}, nil
}

func (m *mockConnector) Driver() driver.Driver { return nil }

type mockConn struct{ m *mockConnector }

func (c *mockConn) Prepare(query string) (driver.Stmt, error) {
	return &mockStmt{m: c.m}, nil
}
func (c *mockConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return &mockStmt{m: c.m}, nil
}
func (c *mockConn) Close() error              { return nil }
func (c *mockConn) Begin() (driver.Tx, error) { return nil, nil }

type mockStmt struct{ m *mockConnector }

func (s *mockStmt) Close() error                               { return nil }
func (s *mockStmt) NumInput() int                              { return -1 }
func (s *mockStmt) Exec([]driver.Value) (driver.Result, error) { return nil, nil }
func (s *mockStmt) Query([]driver.Value) (driver.Rows, error)  { return nil, nil }
func (s *mockStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if _, ok := nv.Value.(string); ok {
		return nil
	}
	return driver.ErrRemoveArgument
}
func (s *mockStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	n := int(s.m.queriesRun.Add(1))
	if n > s.m.maxQueries {
		if s.m.cancelAfter != nil {
			s.m.cancelAfter()
		}
		return nil, context.Canceled
	}
	s.m.mu.Lock()
	cp := make([]driver.NamedValue, len(args))
	copy(cp, args)
	s.m.seenArgs = append(s.m.seenArgs, cp)
	s.m.mu.Unlock()

	return &mockRows{total: s.m.rowsPerQuery}, nil
}

type mockRows struct {
	total int
	pos   int
}

func (r *mockRows) Columns() []string { return []string{"C1", "C2"} }
func (r *mockRows) Close() error      { return nil }
func (r *mockRows) Next(dest []driver.Value) error {
	if r.pos >= r.total {
		return io.EOF
	}
	r.pos++
	dest[0] = int64(r.pos)
	dest[1] = "val"
	return nil
}

func TestRunWorkerModes(t *testing.T) {
	for _, tc := range []struct {
		mode         string
		rowsPerQuery int
		maxQueries   int
	}{
		{mode: "driver", rowsPerQuery: 2500, maxQueries: 2},
		{mode: "sql", rowsPerQuery: 300, maxQueries: 3},
		{mode: "unbox", rowsPerQuery: 1025, maxQueries: 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			mc := &mockConnector{
				rowsPerQuery: tc.rowsPerQuery,
				maxQueries:   tc.maxQueries,
				cancelAfter:  cancel,
			}
			db := sql.OpenDB(mc)
			defer db.Close()

			var counters benchCounters
			var chunkSeq atomic.Uint64
			cfg := workerConfig{
				Query:    "SELECT C1, C2 FROM T WHERE ROWID BETWEEN CHARTOROWID(:1) AND CHARTOROWID(:2)",
				ScanMode: tc.mode,
				Chunks: []rowidChunk{
					{Start: "AAA", End: "BBB"},
					{Start: "CCC", End: "DDD"},
				},
				ChunkSeq:        &chunkSeq,
				DriverArgs:      []any{12345}, // removed by CheckNamedValue in mock
				DriverNamedArgs: []driver.NamedValue{{Value: 12345}},
			}

			runWorker(ctx, db, cfg, &counters)

			wantRows := uint64(tc.rowsPerQuery * tc.maxQueries)
			if got := counters.totalRows.Load(); got != wantRows {
				t.Fatalf("mode=%s: expected %d rows, got %d (errors=%d)", tc.mode, wantRows, got, counters.totalErrors.Load())
			}
			if got := counters.totalErrors.Load(); got != 0 {
				t.Fatalf("mode=%s: unexpected errors: %d", tc.mode, got)
			}

			mc.mu.Lock()
			defer mc.mu.Unlock()
			if len(mc.seenArgs) != tc.maxQueries {
				t.Fatalf("mode=%s: expected %d queries, got %d", tc.mode, tc.maxQueries, len(mc.seenArgs))
			}
			if len(mc.seenArgs[0]) != 2 || mc.seenArgs[0][0].Value != "AAA" || mc.seenArgs[0][1].Value != "BBB" {
				t.Fatalf("mode=%s: unexpected chunk bind args: %#v", tc.mode, mc.seenArgs[0])
			}
			if tc.maxQueries > 1 {
				if len(mc.seenArgs[1]) != 2 || mc.seenArgs[1][0].Value != "CCC" || mc.seenArgs[1][1].Value != "DDD" {
					t.Fatalf("mode=%s: unexpected second chunk bind args: %#v", tc.mode, mc.seenArgs[1])
				}
			}
		})
	}
}

func TestBuildSelectQueryNoFilter(t *testing.T) {
	q := buildSelectQuery(`"SCOTT"."EMP"`, "", 0, 0, false)
	if !strings.HasPrefix(q, "SELECT * FROM") || q != `SELECT * FROM "SCOTT"."EMP"` {
		t.Fatalf("unexpected query: %s", q)
	}
}

func TestMinDiscoverRows(t *testing.T) {
	for _, tc := range []struct {
		fetchRows int
		want      int
	}{
		{fetchRows: 0, want: 10000},
		{fetchRows: 500, want: 10000},
		{fetchRows: 10000, want: 10000},
		{fetchRows: 50000, want: 50000},
	} {
		if got := minDiscoverRows(tc.fetchRows); got != tc.want {
			t.Fatalf("minDiscoverRows(%d) = %d, want %d", tc.fetchRows, got, tc.want)
		}
	}
}
