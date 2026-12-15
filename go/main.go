package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

const (
	defaultConcurrency     = 16
	defaultPrefetchRows    = 2000
	defaultMinDiscoverRows = 10000
	rowFlushBatch          = 1024
	defaultPingTimeout     = 15 * time.Second
)

type tableCandidate struct {
	Owner       string
	TableName   string
	ColumnCount int64
	TotalWidth  int64
	EstRows     int64
	AvgRowLen   int64
}

type connConfig struct {
	DSN                  string
	User                 string
	Password             string
	Host                 string
	Port                 int
	Service              string
	SID                  string
	SSL                  string
	SSLVerify            string
	Wallet               string
	WalletPassword       string
	PrefetchRows         int
	PrefetchRowsExplicit bool
	LobFetch             string
}

type rowidChunk struct {
	Start string
	End   string
}

type benchCounters struct {
	totalRows    atomic.Uint64
	totalQueries atomic.Uint64
	totalErrors  atomic.Uint64
	firstErrOnce sync.Once
}

func (c *benchCounters) recordError(stage string, err error) {
	if err == nil {
		return
	}
	c.totalErrors.Add(1)
	c.firstErrOnce.Do(func() {
		fmt.Fprintf(os.Stderr, "first %s error: %v\n", stage, err)
	})
}

type workerConfig struct {
	Query           string
	ScanMode        string
	Chunks          []rowidChunk
	ChunkSeq        *atomic.Uint64
	DriverArgs      []any
	DriverNamedArgs []driver.NamedValue
}

func parseConnConfig(getenv func(string) string) (connConfig, error) {
	rawPrefetch := strings.TrimSpace(getenv("ORACLE_PREFETCH_ROWS"))
	prefetchRows, err := parsePositiveIntEnv(getenv, "ORACLE_PREFETCH_ROWS", defaultPrefetchRows)
	if err != nil {
		return connConfig{}, err
	}

	lobFetch := strings.ToUpper(strings.TrimSpace(getenv("ORACLE_LOB_FETCH")))
	if lobFetch != "" {
		switch lobFetch {
		case "INLINE", "PRE", "STREAM", "POST":
		default:
			return connConfig{}, fmt.Errorf("invalid ORACLE_LOB_FETCH %q: must be INLINE, PRE, STREAM, or POST", lobFetch)
		}
	}

	cfg := connConfig{
		PrefetchRows:         prefetchRows,
		PrefetchRowsExplicit: rawPrefetch != "",
		LobFetch:             lobFetch,
	}

	if dsn := strings.TrimSpace(getenv("ORACLE_DSN")); dsn != "" {
		cfg.DSN = dsn
		return cfg, nil
	}

	user := strings.TrimSpace(getenv("ORACLE_USER"))
	password := getenv("ORACLE_PASSWORD")
	host := strings.TrimSpace(getenv("ORACLE_HOST"))
	if host == "" {
		host = "localhost"
	}

	portStr := strings.TrimSpace(getenv("ORACLE_PORT"))
	if portStr == "" {
		portStr = "1521"
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return connConfig{}, fmt.Errorf("invalid ORACLE_PORT %q: must be an integer between 1 and 65535", portStr)
	}

	service := strings.TrimSpace(getenv("ORACLE_SERVICE"))
	if service == "" {
		service = strings.TrimSpace(getenv("ORACLE_SERVICE_NAME"))
	}
	sid := strings.TrimSpace(getenv("ORACLE_SID"))

	var missing []string
	if user == "" {
		missing = append(missing, "ORACLE_USER")
	}
	if password == "" {
		missing = append(missing, "ORACLE_PASSWORD")
	}
	if service == "" && sid == "" {
		missing = append(missing, "ORACLE_SERVICE (or ORACLE_SID)")
	}
	if len(missing) > 0 {
		return connConfig{}, fmt.Errorf("missing required environment variables: %s (or set ORACLE_DSN)", strings.Join(missing, ", "))
	}

	cfg.User = user
	cfg.Password = password
	cfg.Host = host
	cfg.Port = port
	cfg.Service = service
	cfg.SID = sid
	cfg.SSL = strings.TrimSpace(getenv("ORACLE_SSL"))
	cfg.SSLVerify = strings.TrimSpace(getenv("ORACLE_SSL_VERIFY"))
	cfg.Wallet = strings.TrimSpace(getenv("ORACLE_WALLET"))
	cfg.WalletPassword = getenv("ORACLE_WALLET_PASSWORD")
	return cfg, nil
}

func quoteOracleIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func formatIdentPart(raw, envName string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("invalid %s %q: empty identifier", envName, raw)
	}
	if strings.HasPrefix(p, `"`) && strings.HasSuffix(p, `"`) && len(p) >= 2 {
		inner := strings.ReplaceAll(p[1:len(p)-1], `""`, `"`)
		if inner == "" {
			return "", fmt.Errorf("invalid %s %q: empty quoted identifier", envName, raw)
		}
		return quoteOracleIdent(inner), nil
	}
	for _, r := range p {
		if unicode.IsSpace(r) {
			return "", fmt.Errorf("invalid %s %q: unquoted identifier cannot contain whitespace", envName, raw)
		}
	}
	for _, bad := range []string{";", `'`, `"`, "--", "/*", "*/"} {
		if strings.Contains(p, bad) {
			return "", fmt.Errorf("invalid %s %q: disallowed token %q", envName, raw, bad)
		}
	}
	return quoteOracleIdent(strings.ToUpper(p)), nil
}

func formatTableRef(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("ORACLE_TABLE cannot be empty")
	}
	parts := strings.Split(trimmed, ".")
	if len(parts) > 2 {
		return "", fmt.Errorf("invalid ORACLE_TABLE %q: expected TABLE or OWNER.TABLE", raw)
	}

	quoted := make([]string, 0, len(parts))
	for _, part := range parts {
		q, err := formatIdentPart(part, "ORACLE_TABLE")
		if err != nil {
			return "", err
		}
		quoted = append(quoted, q)
	}
	return strings.Join(quoted, "."), nil
}

func formatColumnList(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	parts := strings.Split(trimmed, ",")
	quoted := make([]string, 0, len(parts))
	for _, part := range parts {
		q, err := formatIdentPart(part, "ORACLE_COLUMNS")
		if err != nil {
			return "", err
		}
		quoted = append(quoted, q)
	}
	return strings.Join(quoted, ", "), nil
}

func unquoteOracleIdent(ident string) string {
	s := strings.TrimSpace(ident)
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return strings.ToUpper(s)
}

func parseOwnerAndTable(tableRef string) (string, string) {
	parts := strings.SplitN(tableRef, ".", 2)
	if len(parts) == 2 {
		return unquoteOracleIdent(parts[0]), unquoteOracleIdent(parts[1])
	}
	return "", unquoteOracleIdent(parts[0])
}

func parsePositiveIntEnv(getenv func(string) string, key string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a positive integer", key, raw)
	}
	return v, nil
}

func parseConcurrencyEnv(getenv func(string) string) (int, bool, error) {
	raw := strings.TrimSpace(getenv("ORACLE_CONCURRENCY"))
	if raw == "" {
		return defaultConcurrency, false, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, false, fmt.Errorf("invalid ORACLE_CONCURRENCY %q: must be a positive integer", raw)
	}
	return v, true, nil
}

func parseSessionsPerUserLimit(raw string) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "UNLIMITED") || strings.EqualFold(trimmed, "DEFAULT") {
		return 0, false
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func parseNonNegativeIntEnv(getenv func(string) string, key string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a non-negative integer", key, raw)
	}
	return v, nil
}

func parseDurationEnv(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a non-negative duration (e.g. 0, 30s, 1m)", key, raw)
	}
	return d, nil
}

func parseBoolEnv(getenv func(string) string, key string, def bool) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(getenv(key)))
	if raw == "" {
		return def, nil
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid %s %q: must be true/false or 1/0", key, raw)
	}
}

func parseScanMode(getenv func(string) string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(getenv("ORACLE_SCAN_MODE")))
	if mode == "" {
		return "driver", nil
	}
	switch mode {
	case "driver", "sql", "unbox":
		return mode, nil
	default:
		return "", fmt.Errorf("invalid ORACLE_SCAN_MODE %q: must be driver, sql, or unbox", mode)
	}
}

func parsePartitionMode(getenv func(string) string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(getenv("ORACLE_PARTITION_MODE")))
	if mode == "" {
		return "none", nil
	}
	switch mode {
	case "none", "rowid":
		return mode, nil
	default:
		return "", fmt.Errorf("invalid ORACLE_PARTITION_MODE %q: must be none or rowid", mode)
	}
}

func minDiscoverRows(fetchRows int) int {
	if fetchRows > defaultMinDiscoverRows {
		return fetchRows
	}
	return defaultMinDiscoverRows
}

func queryWidestCandidates(ctx context.Context, db *sql.DB, minRows int) ([]tableCandidate, error) {
	numRowsFilter := ""
	if minRows > 0 {
		numRowsFilter = fmt.Sprintf("\n          AND NVL(t.num_rows, 0) >= %d", minRows)
	}

	query := fmt.Sprintf(`
WITH readable_tables AS (
    SELECT /*+ MATERIALIZE */ owner, table_name, NVL(num_rows, 0) AS num_rows, NVL(avg_row_len, 0) AS avg_row_len
    FROM (
        SELECT t.owner, t.table_name, t.num_rows, t.avg_row_len
        FROM all_tables t
        JOIN all_users u ON u.username = t.owner
        WHERE t.temporary = 'N'
          AND t.secondary = 'N'
          AND t.nested = 'NO'
          AND t.external = 'NO'
          AND (u.oracle_maintained = 'N' OR t.owner = USER)%s
        UNION
        SELECT t.owner, t.table_name, t.num_rows, t.avg_row_len
        FROM all_tables t
        JOIN all_tab_privs p
          ON p.table_schema = t.owner
         AND p.table_name = t.table_name
         AND p.privilege IN ('SELECT', 'READ')
        WHERE t.temporary = 'N'
          AND t.secondary = 'N'
          AND t.nested = 'NO'
          AND t.external = 'NO'%s
    )
)
SELECT r.owner, r.table_name, COUNT(*) AS col_cnt, SUM(NVL(c.data_length, 0)) AS total_width,
       r.num_rows, r.avg_row_len
FROM readable_tables r
JOIN all_tab_columns c ON c.owner = r.owner AND c.table_name = r.table_name
GROUP BY r.owner, r.table_name, r.num_rows, r.avg_row_len
ORDER BY total_width DESC, col_cnt DESC, r.num_rows DESC
FETCH FIRST 50 ROWS ONLY`, numRowsFilter, numRowsFilter)

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []tableCandidate
	for rows.Next() {
		var c tableCandidate
		if err := rows.Scan(&c.Owner, &c.TableName, &c.ColumnCount, &c.TotalWidth, &c.EstRows, &c.AvgRowLen); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func probeTableReadable(ctx context.Context, db *sql.DB, tableRef string) (int, bool, error) {
	query := fmt.Sprintf("SELECT * FROM %s FETCH FIRST 1 ROWS ONLY", tableRef)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return 0, false, err
	}
	if len(cols) == 0 {
		return 0, false, errors.New("table returned 0 columns")
	}

	var hasRow bool
	if rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return len(cols), false, err
		}
		hasRow = true
	}
	if err := rows.Err(); err != nil {
		return len(cols), hasRow, err
	}
	return len(cols), hasRow, nil
}

func discoverWidestReadableTable(ctx context.Context, db *sql.DB, minRows int) (tableCandidate, int, error) {
	candidates, err := queryWidestCandidates(ctx, db, minRows)
	if err != nil {
		return tableCandidate{}, 0, fmt.Errorf("failed to query table metadata: %w", err)
	}
	for _, cand := range candidates {
		tableRef := quoteOracleIdent(cand.Owner) + "." + quoteOracleIdent(cand.TableName)
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		colCount, hasRow, err := probeTableReadable(probeCtx, db, tableRef)
		cancel()
		if err != nil {
			continue
		}
		if hasRow {
			return cand, colCount, nil
		}
	}

	return tableCandidate{}, 0, fmt.Errorf("no readable table found with at least %d rows (set ORACLE_TABLE to specify one explicitly)", minRows)
}

func resolveCurrentUser(ctx context.Context, db *sql.DB) (string, error) {
	var user string
	if err := db.QueryRowContext(ctx, "SELECT USER FROM DUAL").Scan(&user); err != nil {
		return "", err
	}
	return strings.TrimSpace(user), nil
}

func querySessionsPerUserLimitSQL(ctx context.Context, db *sql.DB, query string) (int, string, bool, error) {
	var rawLimit sql.NullString
	if err := db.QueryRowContext(ctx, query).Scan(&rawLimit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", false, nil
		}
		return 0, "", false, err
	}
	trimmed := strings.TrimSpace(rawLimit.String)
	limit, _ := parseSessionsPerUserLimit(trimmed)
	return limit, trimmed, true, nil
}

func querySessionsPerUserLimit(ctx context.Context, db *sql.DB) (int, string, error) {
	const dbaProfilesQuery = `
SELECT CASE WHEN UPPER(p.limit) = 'DEFAULT' THEN d.limit ELSE p.limit END
FROM user_users u
JOIN dba_profiles p
  ON p.profile = u.profile
 AND p.resource_name = 'SESSIONS_PER_USER'
LEFT JOIN dba_profiles d
  ON d.profile = 'DEFAULT'
 AND d.resource_name = 'SESSIONS_PER_USER'`
	const userLimitsQuery = `SELECT limit FROM user_resource_limits WHERE resource_name = 'SESSIONS_PER_USER'`

	dbaCtx, dbaCancel := context.WithTimeout(ctx, 15*time.Second)
	limit, raw, found, dbaErr := querySessionsPerUserLimitSQL(dbaCtx, db, dbaProfilesQuery)
	dbaCancel()
	if dbaErr == nil && found {
		return limit, raw, nil
	}

	userCtx, userCancel := context.WithTimeout(ctx, 30*time.Second)
	limit, raw, found, userErr := querySessionsPerUserLimitSQL(userCtx, db, userLimitsQuery)
	userCancel()
	if userErr == nil {
		if found {
			return limit, raw, nil
		}
		return 0, "", nil
	}
	if dbaErr != nil {
		return 0, "", fmt.Errorf("dba_profiles: %v; user_resource_limits: %w", dbaErr, userErr)
	}
	return 0, "", userErr
}

func resolveNonLobColumns(ctx context.Context, db *sql.DB, owner, table string) (string, int, error) {
	query := `
SELECT column_name, data_type
FROM all_tab_columns
WHERE owner = :1 AND table_name = :2
ORDER BY column_id`
	rows, err := db.QueryContext(ctx, query, owner, table)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()

	var cols []string
	var skipped int
	for rows.Next() {
		var colName, dataType string
		if err := rows.Scan(&colName, &dataType); err != nil {
			return "", 0, err
		}
		switch strings.ToUpper(strings.TrimSpace(dataType)) {
		case "CLOB", "NCLOB", "BLOB", "BFILE", "LONG", "LONG RAW", "XMLTYPE":
			skipped++
		default:
			cols = append(cols, quoteOracleIdent(colName))
		}
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	if len(cols) == 0 {
		return "", skipped, fmt.Errorf("table %s.%s has no non-LOB columns", owner, table)
	}
	return strings.Join(cols, ", "), skipped, nil
}

func queryRowIDChunks(ctx context.Context, db *sql.DB, query string, args ...any) ([]rowidChunk, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chunks []rowidChunk
	for rows.Next() {
		var c rowidChunk
		if err := rows.Scan(&c.Start, &c.End); err != nil {
			return nil, err
		}
		chunks = append(chunks, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return chunks, nil
}

func discoverRowIDChunks(ctx context.Context, db *sql.DB, owner, table string) ([]rowidChunk, error) {
	dbaQuery := `
SELECT DBMS_ROWID.ROWID_CREATE(1, o.data_object_id, e.relative_fno, e.block_id, 0),
       DBMS_ROWID.ROWID_CREATE(1, o.data_object_id, e.relative_fno, e.block_id + e.blocks - 1, 32767)
FROM dba_extents e
JOIN all_objects o
  ON o.owner = e.owner
 AND o.object_name = e.segment_name
 AND NVL(o.subobject_name, '-') = NVL(e.partition_name, '-')
WHERE e.owner = :1
  AND e.segment_name = :2
  AND o.data_object_id IS NOT NULL
ORDER BY e.relative_fno, e.block_id`

	chunks, err := queryRowIDChunks(ctx, db, dbaQuery, owner, table)
	if err == nil {
		return chunks, nil
	}

	curUser, userErr := resolveCurrentUser(ctx, db)
	if userErr == nil && strings.EqualFold(curUser, owner) {
		userQuery := `
SELECT DBMS_ROWID.ROWID_CREATE(1, o.data_object_id, e.relative_fno, e.block_id, 0),
       DBMS_ROWID.ROWID_CREATE(1, o.data_object_id, e.relative_fno, e.block_id + e.blocks - 1, 32767)
FROM user_extents e
JOIN user_objects o
  ON o.object_name = e.segment_name
 AND NVL(o.subobject_name, '-') = NVL(e.partition_name, '-')
WHERE e.segment_name = :1
  AND o.data_object_id IS NOT NULL
ORDER BY e.relative_fno, e.block_id`
		if userChunks, fallbackErr := queryRowIDChunks(ctx, db, userQuery, table); fallbackErr == nil {
			return userChunks, nil
		}
	}
	return nil, err
}

func buildSelectQuery(tableRef, columnsExpr string, parallel, fetchRows int, hasRowIDFilter bool) string {
	cols := "*"
	if columnsExpr != "" {
		cols = columnsExpr
	}
	hint := ""
	if parallel > 0 {
		hint = fmt.Sprintf("/*+ PARALLEL(%d) */ ", parallel)
	}
	query := fmt.Sprintf("SELECT %s%s FROM %s", hint, cols, tableRef)
	if hasRowIDFilter {
		query += " WHERE ROWID BETWEEN CHARTOROWID(:1) AND CHARTOROWID(:2)"
	}
	if fetchRows > 0 {
		query += fmt.Sprintf(" FETCH FIRST %d ROWS ONLY", fetchRows)
	}
	return query
}

func nextChunkNamedArgs(cfg workerConfig) []driver.NamedValue {
	var args []driver.NamedValue
	if len(cfg.Chunks) > 0 && cfg.ChunkSeq != nil {
		idx := cfg.ChunkSeq.Add(1) - 1
		chunk := cfg.Chunks[idx%uint64(len(cfg.Chunks))]
		args = append(args,
			driver.NamedValue{Ordinal: 1, Value: chunk.Start},
			driver.NamedValue{Ordinal: 2, Value: chunk.End},
		)
	}
	if len(cfg.DriverNamedArgs) > 0 {
		args = append(args, cfg.DriverNamedArgs...)
	}
	return args
}

func nextChunkArgs(cfg workerConfig) []any {
	var args []any
	if len(cfg.Chunks) > 0 && cfg.ChunkSeq != nil {
		idx := cfg.ChunkSeq.Add(1) - 1
		chunk := cfg.Chunks[idx%uint64(len(cfg.Chunks))]
		args = append(args, chunk.Start, chunk.End)
	}
	if len(cfg.DriverArgs) > 0 {
		args = append(args, cfg.DriverArgs...)
	}
	return args
}

func filterNamedArgs(checker driver.NamedValueChecker, args []driver.NamedValue) ([]driver.NamedValue, error) {
	if checker == nil || len(args) == 0 {
		return args, nil
	}
	filtered := make([]driver.NamedValue, 0, len(args))
	for i := range args {
		nv := args[i]
		err := checker.CheckNamedValue(&nv)
		if errors.Is(err, driver.ErrRemoveArgument) {
			continue
		}
		if err != nil {
			return nil, err
		}
		filtered = append(filtered, nv)
	}
	return filtered, nil
}

func runDriverModeOnConn(ctx context.Context, conn *sql.Conn, cfg workerConfig, counters *benchCounters) error {
	return conn.Raw(func(driverConn any) error {
		var stmt driver.Stmt
		var stmtQuery driver.StmtQueryContext
		var queryer driver.QueryerContext

		if prep, ok := driverConn.(driver.ConnPrepareContext); ok {
			prepared, err := prep.PrepareContext(ctx, cfg.Query)
			if err != nil {
				return err
			}
			if sq, ok := prepared.(driver.StmtQueryContext); ok {
				stmt = prepared
				stmtQuery = sq
				defer stmt.Close()
			} else {
				_ = prepared.Close()
			}
		}
		if stmtQuery == nil {
			qc, ok := driverConn.(driver.QueryerContext)
			if !ok {
				return errors.New("driver does not implement StmtQueryContext or QueryerContext")
			}
			queryer = qc
		}

		var dest []driver.Value
		for ctx.Err() == nil {
			rawArgs := nextChunkNamedArgs(cfg)
			var checker driver.NamedValueChecker
			if stmt != nil {
				checker, _ = stmt.(driver.NamedValueChecker)
			} else {
				checker, _ = driverConn.(driver.NamedValueChecker)
			}
			execArgs, err := filterNamedArgs(checker, rawArgs)
			if err != nil {
				return err
			}

			var rows driver.Rows
			if stmtQuery != nil {
				rows, err = stmtQuery.QueryContext(ctx, execArgs)
			} else {
				rows, err = queryer.QueryContext(ctx, cfg.Query, execArgs)
			}
			if err != nil {
				return err
			}

			colCount := len(rows.Columns())
			if len(dest) != colCount {
				dest = make([]driver.Value, colCount)
			}

			var localRows uint64
			for {
				err = rows.Next(dest)
				if err != nil {
					break
				}
				localRows++
				if localRows >= rowFlushBatch {
					counters.totalRows.Add(localRows)
					localRows = 0
					if ctx.Err() != nil {
						break
					}
				}
			}
			if localRows > 0 {
				counters.totalRows.Add(localRows)
			}
			_ = rows.Close()

			if err != nil && !errors.Is(err, io.EOF) {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if ctx.Err() == nil {
				counters.totalQueries.Add(1)
			}
		}
		return nil
	})
}

func runSQLModeOnConn(ctx context.Context, conn *sql.Conn, cfg workerConfig, counters *benchCounters) error {
	stmt, err := conn.PrepareContext(ctx, cfg.Query)
	if err != nil {
		return err
	}
	defer stmt.Close()

	var vals []any
	var ptrs []any

	for ctx.Err() == nil {
		args := nextChunkArgs(cfg)
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil {
			return err
		}

		if cfg.ScanMode == "unbox" && ptrs == nil {
			cols, colErr := rows.Columns()
			if colErr != nil {
				_ = rows.Close()
				return colErr
			}
			vals = make([]any, len(cols))
			ptrs = make([]any, len(cols))
			for j := range vals {
				ptrs[j] = &vals[j]
			}
		}

		var localRows uint64
		for rows.Next() {
			if cfg.ScanMode == "unbox" {
				if err := rows.Scan(ptrs...); err != nil {
					counters.recordError("unbox", err)
					continue
				}
			}
			localRows++
			if localRows >= rowFlushBatch {
				counters.totalRows.Add(localRows)
				localRows = 0
				if ctx.Err() != nil {
					break
				}
			}
		}
		if localRows > 0 {
			counters.totalRows.Add(localRows)
		}
		rowsErr := rows.Err()
		_ = rows.Close()

		if rowsErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			return rowsErr
		}
		if ctx.Err() == nil {
			counters.totalQueries.Add(1)
		}
	}
	return nil
}

func runWorker(ctx context.Context, db *sql.DB, cfg workerConfig, counters *benchCounters) {
	for ctx.Err() == nil {
		conn, err := db.Conn(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			counters.recordError("conn", err)
			continue
		}

		if cfg.ScanMode == "driver" {
			err = runDriverModeOnConn(ctx, conn, cfg, counters)
		} else {
			err = runSQLModeOnConn(ctx, conn, cfg, counters)
		}
		_ = conn.Close()

		if err != nil && ctx.Err() == nil {
			counters.recordError("query", err)
		}
	}
}

type cliOptions struct {
	Ping bool
}

// parseCLIOptions parses command line flags. Positional arguments (e.g. an env name
// forwarded by wrapper scripts) are ignored, and flags may appear anywhere.
func parseCLIOptions(args []string) (cliOptions, error) {
	var opts cliOptions
	fs := flag.NewFlagSet("oracle-bench", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.BoolVar(&opts.Ping, "ping", false, "only run a single db.Ping (connectivity check) and exit; skips the benchmark")

	var flagArgs []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return cliOptions{}, err
	}
	return opts, nil
}

func runPing(ctx context.Context, db *sql.DB, timeout time.Duration) (time.Duration, error) {
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	err := db.PingContext(pingCtx)
	return time.Since(start), err
}

func main() {
	log.SetFlags(0)

	opts, err := parseCLIOptions(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}

	connCfg, err := parseConnConfig(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	if opts.Ping {
		pingSigCtx, pingStop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer pingStop()

		pingDB, err := openOracleDB(connCfg)
		if err != nil {
			log.Fatalf("failed to open oracle connection: %v", err)
		}
		defer pingDB.Close()

		elapsed, err := runPing(pingSigCtx, pingDB, defaultPingTimeout)
		if err != nil {
			log.Fatalf("ping failed | driver=%s | elapsed=%s | error=%v", driverName(), elapsed.Round(time.Millisecond), err)
		}
		fmt.Printf("ping ok | driver=%s | elapsed=%s\n", driverName(), elapsed.Round(time.Millisecond))
		return
	}

	concurrency, concurrencyExplicit, err := parseConcurrencyEnv(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	duration, err := parseDurationEnv(os.Getenv, "ORACLE_DURATION", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	fetchRows, err := parseNonNegativeIntEnv(os.Getenv, "ORACLE_FETCH_ROWS", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	scanMode, err := parseScanMode(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	partitionMode, err := parsePartitionMode(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	excludeLobs, err := parseBoolEnv(os.Getenv, "ORACLE_EXCLUDE_LOBS", false)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	parallel, err := parseNonNegativeIntEnv(os.Getenv, "ORACLE_PARALLEL", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	columnsExpr, err := formatColumnList(os.Getenv("ORACLE_COLUMNS"))
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	rawTable := strings.TrimSpace(os.Getenv("ORACLE_TABLE"))
	var tableRef string
	if rawTable != "" {
		tableRef, err = formatTableRef(rawTable)
		if err != nil {
			log.Fatalf("configuration error: %v", err)
		}
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := openOracleDB(connCfg)
	if err != nil {
		log.Fatalf("failed to open oracle connection: %v", err)
	}
	defer db.Close()

	db.SetConnMaxLifetime(5 * time.Minute)

	// NOTE: the benchmark flow must not use db.Ping*: some environments (e.g. UAT) block the
	// Oracle ping packet. Use the standalone -ping option for a ping-only check.
	// Warm up with a regular pooled connection instead.
	if tableRef == "" {
		dialCtx, dialCancel := context.WithTimeout(sigCtx, 15*time.Second)
		conn, dialErr := db.Conn(dialCtx)
		dialCancel()
		if dialErr != nil {
			log.Fatalf("failed to connect to oracle database: %v", dialErr)
		}
		_ = conn.Close()
	}

	if !concurrencyExplicit {
		connOK := true
		if tableRef != "" {
			dialCtx, dialCancel := context.WithTimeout(sigCtx, 15*time.Second)
			conn, dialErr := db.Conn(dialCtx)
			dialCancel()
			if dialErr != nil {
				connOK = false
				fmt.Fprintf(os.Stderr, "warning: failed to connect while querying SESSIONS_PER_USER (%v); falling back to default concurrency=%d\n", dialErr, defaultConcurrency)
			} else {
				_ = conn.Close()
			}
		}
		if connOK {
			limitStart := time.Now()
			sessionsLimit, rawLimit, limitErr := querySessionsPerUserLimit(sigCtx, db)
			if limitErr != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to query SESSIONS_PER_USER after %s (%v); falling back to default concurrency=%d\n",
					time.Since(limitStart).Round(time.Millisecond), limitErr, defaultConcurrency)
			} else if sessionsLimit > 0 {
				concurrency = sessionsLimit
				fmt.Printf("auto-detected concurrency=%d (from SESSIONS_PER_USER=%s)\n", concurrency, rawLimit)
			} else if rawLimit != "" {
				fmt.Printf("SESSIONS_PER_USER=%s; using default concurrency=%d\n", rawLimit, defaultConcurrency)
			}
		}
	}

	db.SetMaxOpenConns(concurrency)
	db.SetMaxIdleConns(concurrency)

	durationLabel := "unlimited"
	if duration > 0 {
		durationLabel = duration.String()
	}
	fetchRowsLabel := "unlimited"
	if fetchRows > 0 {
		fetchRowsLabel = strconv.Itoa(fetchRows)
	}

	var owner, tableName string
	if tableRef != "" {
		owner, tableName = parseOwnerAndTable(tableRef)
		fmt.Printf("driver=%s | target table (from ORACLE_TABLE): %s | prefetch_rows=%d | scan_mode=%s | partition_mode=%s | parallel=%d | fetch_rows=%s | concurrency=%d | duration=%s\n",
			driverName(), tableRef, connCfg.PrefetchRows, scanMode, partitionMode, parallel, fetchRowsLabel, concurrency, durationLabel)
	} else {
		discoverCtx, discoverCancel := context.WithTimeout(context.Background(), 45*time.Second)
		cand, colCount, err := discoverWidestReadableTable(discoverCtx, db, minDiscoverRows(fetchRows))
		discoverCancel()
		if err != nil {
			log.Fatalf("auto-discovery error: %v", err)
		}
		owner = cand.Owner
		tableName = cand.TableName
		tableRef = quoteOracleIdent(cand.Owner) + "." + quoteOracleIdent(cand.TableName)
		fmt.Printf("driver=%s | target table (auto-discovered widest): %s | columns=%d | total_width=%d | est_rows=%d | avg_row_len=%d | prefetch_rows=%d | scan_mode=%s | partition_mode=%s | parallel=%d | fetch_rows=%s | concurrency=%d | duration=%s\n",
			driverName(), tableRef, colCount, cand.TotalWidth, cand.EstRows, cand.AvgRowLen, connCfg.PrefetchRows, scanMode, partitionMode, parallel, fetchRowsLabel, concurrency, durationLabel)
	}

	if (columnsExpr == "" && excludeLobs) || partitionMode == "rowid" {
		if owner == "" {
			metaCtx, metaCancel := context.WithTimeout(context.Background(), 10*time.Second)
			resolvedOwner, err := resolveCurrentUser(metaCtx, db)
			metaCancel()
			if err != nil {
				log.Fatalf("failed to resolve current Oracle user: %v", err)
			}
			owner = resolvedOwner
		}
	}

	if columnsExpr == "" && excludeLobs {
		colCtx, colCancel := context.WithTimeout(context.Background(), 15*time.Second)
		nonLobCols, skipped, err := resolveNonLobColumns(colCtx, db, owner, tableName)
		colCancel()
		if err != nil {
			log.Fatalf("failed to resolve non-LOB columns: %v", err)
		}
		columnsExpr = nonLobCols
		fmt.Printf("exclude_lobs=true | skipped_lob_columns=%d\n", skipped)
	}

	var chunks []rowidChunk
	if partitionMode == "rowid" {
		chunkCtx, chunkCancel := context.WithTimeout(context.Background(), 30*time.Second)
		discovered, err := discoverRowIDChunks(chunkCtx, db, owner, tableName)
		chunkCancel()
		if err != nil || len(discovered) == 0 {
			if err != nil {
				fmt.Fprintf(os.Stderr, "warning: rowid partition discovery failed (%v); falling back to partition_mode=none\n", err)
			} else {
				fmt.Fprintf(os.Stderr, "warning: no extents found for %s.%s; falling back to partition_mode=none\n", owner, tableName)
			}
			partitionMode = "none"
		} else {
			chunks = discovered
			fmt.Printf("rowid_chunks=%d\n", len(chunks))
		}
	}

	query := buildSelectQuery(tableRef, columnsExpr, parallel, fetchRows, len(chunks) > 0)
	fmt.Printf("query: %s\n", query)

	var counters benchCounters
	var chunkSeq atomic.Uint64

	var ctx context.Context
	var cancel context.CancelFunc
	if duration > 0 {
		ctx, cancel = context.WithTimeout(sigCtx, duration)
	} else {
		ctx, cancel = context.WithCancel(sigCtx)
	}
	defer cancel()

	startTime := time.Now()

	var statsWG sync.WaitGroup
	statsWG.Add(1)
	// 每秒统计一次 Rows/s 和 QPS
	go func() {
		defer statsWG.Done()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		var prevRows, prevQueries, prevErrors uint64
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				curRows := counters.totalRows.Load()
				curQueries := counters.totalQueries.Load()
				curErrors := counters.totalErrors.Load()
				fmt.Printf("time=%s | rows/s=%d | qps=%d | err/s=%d | total_rows=%d | total_errors=%d\n",
					time.Now().Format("15:04:05"),
					curRows-prevRows,
					curQueries-prevQueries,
					curErrors-prevErrors,
					curRows,
					curErrors,
				)
				prevRows = curRows
				prevQueries = curQueries
				prevErrors = curErrors
			}
		}
	}()

	wCfg := workerConfig{
		Query:           query,
		ScanMode:        scanMode,
		Chunks:          chunks,
		ChunkSeq:        &chunkSeq,
		DriverArgs:      driverQueryArgs(connCfg.PrefetchRows),
		DriverNamedArgs: driverNamedQueryArgs(connCfg.PrefetchRows),
	}

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runWorker(ctx, db, wCfg, &counters)
		}()
	}

	wg.Wait()
	cancel()
	statsWG.Wait()

	elapsed := time.Since(startTime).Seconds()
	finalRows := counters.totalRows.Load()
	finalQueries := counters.totalQueries.Load()
	finalErrors := counters.totalErrors.Load()
	var avgRowsPerSec, avgQPS float64
	if elapsed > 0 {
		avgRowsPerSec = float64(finalRows) / elapsed
		avgQPS = float64(finalQueries) / elapsed
	}
	fmt.Printf("summary | elapsed=%.2fs | total_rows=%d | total_queries=%d | total_errors=%d | avg_rows/s=%.2f | avg_qps=%.2f\n",
		elapsed, finalRows, finalQueries, finalErrors, avgRowsPerSec, avgQPS,
	)
}
