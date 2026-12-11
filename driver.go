// Pure-Go Oracle driver backed by go-ora (no Oracle Instant Client required).
package main

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	goora "github.com/sijms/go-ora/v2"
)

const connectTimeout = 20 * time.Second

type session struct {
	db            *sql.DB
	conn          *sql.Conn
	user          string
	opMu          sync.Mutex
	mu            sync.Mutex
	autoCommit    bool
	tx            *sql.Tx
	charsetCache  map[string][]int
	noDbaSegments bool
	ddlTransform  string
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *session) on() queryer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tx != nil {
		return s.tx
	}
	return s.conn
}

func (s *session) inTransaction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tx != nil
}

func (s *session) begin() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.autoCommit || s.tx != nil {
		return nil
	}
	tx, err := s.conn.BeginTx(context.Background(), nil)
	if err == nil {
		s.tx = tx
	}
	return err
}

func (s *session) end(commit bool) error {
	s.mu.Lock()
	tx := s.tx
	s.tx = nil
	s.mu.Unlock()
	if tx == nil {
		return nil
	}
	if commit {
		return tx.Commit()
	}
	return tx.Rollback()
}

type queryKey struct{ connection, query string }

type OracleDriver struct {
	lock     sync.Mutex
	sessions map[string]*session
	running  map[queryKey]context.CancelFunc
	next     atomic.Uint64
}

func NewOracleDriver() *OracleDriver {
	return &OracleDriver{sessions: map[string]*session{}, running: map[queryKey]context.CancelFunc{}}
}

func connectURL(config ConnectionConfig, password *string) (string, error) {
	if config.Kind != "oracle" {
		return "", invalidConfig(fmt.Sprintf("expected an Oracle config, got %s", config.Kind))
	}
	for _, f := range []struct{ n, v string }{{"host", config.Host}, {"service name", config.ServiceName}, {"user", config.User}} {
		if strings.TrimSpace(f.v) == "" {
			return "", invalidConfig(f.n + " is required")
		}
	}
	if config.Port <= 0 || config.Port > 65535 {
		return "", invalidConfig("port is required")
	}
	if password == nil {
		return "", invalidConfig("password is required")
	}
	if config.ConnectBy != "" && config.ConnectBy != "serviceName" && config.ConnectBy != "sid" {
		return "", invalidConfig("unsupported connectBy: " + config.ConnectBy)
	}
	if config.SSLMode != "" && config.SSLMode != "disable" && config.SSLMode != "prefer" && config.SSLMode != "require" {
		return "", invalidConfig("unsupported sslMode: " + config.SSLMode)
	}
	host, name := strings.TrimSpace(config.Host), strings.TrimSpace(config.ServiceName)
	opts := map[string]string{"PREFETCH_ROWS": "1000"}
	if config.SSLMode == "require" || config.SSLMode == "prefer" {
		opts["SSL"], opts["SSL Verify"] = "enable", "false"
	}
	if config.ConnectBy == "sid" {
		opts["SID"] = name
		return goora.BuildUrl(host, config.Port, "", config.User, *password, opts), nil
	}
	return goora.BuildUrl(host, config.Port, name, config.User, *password, opts), nil
}

func dialOnce(config ConnectionConfig, password *string) (*session, error) {
	url, err := connectURL(config, password)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("oracle", url)
	if err != nil {
		return nil, connectError(err)
	}
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err == nil {
		err = conn.PingContext(ctx)
	}
	if err != nil {
		db.Close()
		return nil, connectError(err)
	}
	return &session{db: db, conn: conn, user: strings.ToUpper(strings.TrimSpace(config.User)), autoCommit: true, charsetCache: map[string][]int{}}, nil
}

func open(config ConnectionConfig, password *string) (*session, error) {
	s, err := dialOnce(config, password)
	if err != nil && config.SSLMode == "prefer" {
		if e, ok := err.(*DatabaseError); !ok || (e.Code != "authenticationFailed" && e.Code != "invalidConfig") {
			plain := config
			plain.SSLMode = "disable"
			if fb, ferr := dialOnce(plain, password); ferr == nil {
				return fb, nil
			}
		}
	}
	return s, err
}

func (s *session) close() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	_ = s.end(false)
	_ = s.conn.Close()
	return s.db.Close()
}

func (s *session) strings(query string, args ...any) ([]string, error) {
	rows, err := s.text(query, args...)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = row[0].String
	}
	return out, nil
}

func (s *session) text(query string, args ...any) ([][]sql.NullString, error) {
	rows, err := s.on().QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, queryError(err, "")
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, queryError(err, "")
	}
	targets := make([]any, len(cols))
	out := [][]sql.NullString{}
	for rows.Next() {
		row := make([]sql.NullString, len(cols))
		for i := range row {
			targets[i] = &row[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, queryError(err, "")
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, queryError(err, "")
	}
	return out, nil
}

func (s *session) serverVersion() *string {
	for _, q := range []string{
		"SELECT banner FROM v$version WHERE ROWNUM = 1",
		"SELECT product || ' ' || version FROM product_component_version WHERE product LIKE 'Oracle%' AND ROWNUM = 1",
	} {
		if found, err := s.strings(q); err == nil && len(found) > 0 && strings.TrimSpace(found[0]) != "" {
			first := strings.TrimSpace(strings.SplitN(found[0], "\n", 2)[0])
			return &first
		}
	}
	return nil
}

func (d *OracleDriver) session(id string) (*session, error) {
	d.lock.Lock()
	defer d.lock.Unlock()
	if s, ok := d.sessions[id]; ok {
		return s, nil
	}
	return nil, &DatabaseError{Code: "unknownConnection", Connection: id}
}

func withSession[T any](d *OracleDriver, id string, fn func(*session) (T, error)) (T, error) {
	s, err := d.session(id)
	if err != nil {
		var zero T
		return zero, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return fn(s)
}

func (d *OracleDriver) Check() (string, error) { return "纯 Go 实现（go-ora），无需 Oracle Instant Client", nil }

func (d *OracleDriver) Connect(config ConnectionConfig, password *string) (ConnectionSummary, error) {
	s, err := open(config, password)
	if err != nil {
		return ConnectionSummary{}, err
	}
	id := fmt.Sprintf("oracle-%d", d.next.Add(1))
	d.lock.Lock()
	d.sessions[id] = s
	d.lock.Unlock()
	return ConnectionSummary{ID: id, Kind: "oracle", ServerVersion: s.serverVersion()}, nil
}

func (d *OracleDriver) TestConnection(config ConnectionConfig, password *string) (ConnectionSummary, error) {
	s, err := open(config, password)
	if err != nil {
		return ConnectionSummary{}, err
	}
	defer s.close()
	return ConnectionSummary{ID: "test", Kind: "oracle", ServerVersion: s.serverVersion()}, nil
}

func (d *OracleDriver) Disconnect(id string) error {
	d.lock.Lock()
	s, ok := d.sessions[id]
	delete(d.sessions, id)
	var cancels []context.CancelFunc
	for key, cancel := range d.running {
		if key.connection == id {
			cancels = append(cancels, cancel)
		}
	}
	d.lock.Unlock()
	if !ok {
		return &DatabaseError{Code: "unknownConnection", Connection: id}
	}
	for _, cancel := range cancels {
		cancel()
	}
	if err := s.close(); err != nil {
		return connectError(err)
	}
	return nil
}

const oracleSchemas = `'SYS','SYSTEM','OUTLN','DBSNMP','APPQOSSYS','WMSYS','EXFSYS','CTXSYS','XDB','ANONYMOUS',
'ORDSYS','ORDDATA','ORDPLUGINS','SI_INFORMTN_SCHEMA','MDSYS','OLAPSYS','MDDATA','SPATIAL_WFS_ADMIN_USR',
'SPATIAL_CSW_ADMIN_USR','SYSMAN','MGMT_VIEW','APEX_PUBLIC_USER','FLOWS_FILES','DIP','ORACLE_OCM',
'XS$NULL','OWBSYS','OWBSYS_AUDIT','DVSYS','DVF','LBACSYS','AUDSYS','GSMADMIN_INTERNAL','OJVMSYS'`

const hasVisibleObject = `(EXISTS (SELECT 1 FROM all_tables t WHERE t.owner = u.username) OR EXISTS (SELECT 1 FROM all_views v WHERE v.owner = u.username))`

func (d *OracleDriver) ListSchemas(id string) ([]SchemaInfo, error) {
	return withSession(d, id, func(s *session) ([]SchemaInfo, error) {
		q := func(f string) string {
			return `SELECT u.username FROM all_users u WHERE u.username = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') OR (` + f + ` AND ` + hasVisibleObject + `) ORDER BY u.username`
		}
		names, err := s.strings(q(`u.oracle_maintained = 'N'`))
		if e, ok := err.(*DatabaseError); ok && e.SQLState != nil && *e.SQLState == "ORA-00904" {
			names, err = s.strings(q(`u.username NOT IN (` + oracleSchemas + `) AND u.username NOT LIKE 'APEX_%'`))
		}
		if err != nil {
			return nil, err
		}
		out := make([]SchemaInfo, len(names))
		for i, name := range names {
			out[i] = SchemaInfo{Name: name}
		}
		return out, nil
	})
}

func (d *OracleDriver) objects(id, schema, kind, query string) ([]TableInfo, error) {
	return withSession(d, id, func(s *session) ([]TableInfo, error) {
		names, err := s.strings(query, schema)
		if err != nil {
			return nil, err
		}
		out := make([]TableInfo, len(names))
		for i, name := range names {
			out[i] = TableInfo{Schema: schema, Name: name, Kind: kind}
		}
		return out, nil
	})
}

func (d *OracleDriver) ListTables(id, schema string) ([]TableInfo, error) {
	return d.objects(id, schema, "table", `SELECT table_name FROM all_tables WHERE owner = :1 AND nested = 'NO' AND secondary = 'N' AND dropped = 'NO' ORDER BY table_name`)
}

func (d *OracleDriver) ListViews(id, schema string) ([]TableInfo, error) {
	return d.objects(id, schema, "view", "SELECT view_name FROM all_views WHERE owner = :1 ORDER BY view_name")
}

func (d *OracleDriver) DescribeTable(id, schema, table string) (TableDescription, error) {
	return withSession(d, id, func(s *session) (TableDescription, error) {
		rows, err := s.on().QueryContext(context.Background(), `
			SELECT c.column_name, c.data_type, c.char_length, c.data_precision, c.data_scale, c.nullable, c.data_default,
			       CASE WHEN pk.column_name IS NULL THEN 0 ELSE 1 END, cm.comments
			FROM all_tab_columns c
			LEFT JOIN all_col_comments cm ON cm.owner = c.owner AND cm.table_name = c.table_name AND cm.column_name = c.column_name
			LEFT JOIN (SELECT cc.owner, cc.table_name, cc.column_name FROM all_constraints k
			           JOIN all_cons_columns cc ON cc.owner = k.owner AND cc.constraint_name = k.constraint_name WHERE k.constraint_type = 'P') pk
			  ON pk.owner = c.owner AND pk.table_name = c.table_name AND pk.column_name = c.column_name
			WHERE c.owner = :1 AND c.table_name = :2 ORDER BY c.column_id`, schema, table)
		if err != nil {
			return TableDescription{}, queryError(err, "")
		}
		defer rows.Close()
		columns := []ColumnInfo{}
		for rows.Next() {
			var (
				name, dataType, nullable     string
				charLength, precision, scale sql.NullInt64
				defaultValue, comment        sql.NullString
				pk                           int64
			)
			if err := rows.Scan(&name, &dataType, &charLength, &precision, &scale, &nullable, &defaultValue, &pk, &comment); err != nil {
				return TableDescription{}, queryError(err, "")
			}
			col := ColumnInfo{Name: name, DataType: columnType(dataType, charLength, precision, scale), Nullable: nullable == "Y", PrimaryKey: pk == 1}
			if defaultValue.Valid {
				t := strings.TrimSpace(defaultValue.String)
				col.DefaultValue = &t
			}
			if comment.Valid && strings.TrimSpace(comment.String) != "" {
				col.Comment = &comment.String
			}
			columns = append(columns, col)
		}
		if err := rows.Err(); err != nil {
			return TableDescription{}, queryError(err, "")
		}
		if len(columns) == 0 {
			return TableDescription{}, &DatabaseError{Code: "query", Message: fmt.Sprintf("table or view %s.%s not found", schema, table)}
		}
		views, err := s.strings("SELECT view_name FROM all_views WHERE owner = :1 AND view_name = :2", schema, table)
		if err != nil {
			return TableDescription{}, err
		}
		kind := "table"
		if len(views) > 0 {
			kind = "view"
		}
		return TableDescription{Table: TableInfo{Schema: schema, Name: table, Kind: kind}, Columns: columns}, nil
	})
}

func (d *OracleDriver) ExecuteQuery(id string, request QueryRequest) (QueryResult, error) {
	if isMutation(request.SQL) && !request.AllowMutation {
		return QueryResult{}, &DatabaseError{Code: "mutationNotConfirmed"}
	}
	s, err := d.session(id)
	if err != nil {
		return QueryResult{}, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	key := queryKey{id, request.QueryID}
	d.lock.Lock()
	d.running[key] = cancel
	d.lock.Unlock()
	defer func() {
		d.lock.Lock()
		delete(d.running, key)
		d.lock.Unlock()
		cancel()
	}()
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if ctx.Err() != nil {
		return QueryResult{}, &DatabaseError{Code: "cancelled", Query: request.QueryID}
	}
	return run(ctx, s, request)
}

func run(ctx context.Context, s *session, request QueryRequest) (QueryResult, error) {
	started, stmt := time.Now(), stripTerminator(request.SQL)
	result := QueryResult{QueryID: request.QueryID, Columns: []QueryColumn{}, Rows: [][]Value{}}
	fail := func(err error) (QueryResult, error) { return QueryResult{}, queryError(err, request.QueryID) }
	finish := func() (QueryResult, error) {
		result.InTransaction, result.ElapsedMs = s.inTransaction(), time.Since(started).Milliseconds()
		return result, nil
	}
	if kind := transactionControl(stmt); kind != "" {
		if err := s.end(kind == "commit"); err != nil {
			return fail(err)
		}
		return finish()
	}
	if isMutation(stmt) && !isDDL(stmt) {
		if err := s.begin(); err != nil {
			return fail(err)
		}
	}
	if !returnsRows(stmt) {
		done, err := s.on().ExecContext(ctx, stmt)
		if err != nil {
			return fail(err)
		}
		if isDDL(stmt) {
			if err := s.end(true); err != nil {
				return fail(err)
			}
			s.mu.Lock()
			clear(s.charsetCache)
			s.mu.Unlock()
		}
		if !isPLSQL(stmt) {
			if n, err := done.RowsAffected(); err == nil {
				result.RowsAffected = &n
			}
		}
		return finish()
	}
	rows, err := s.on().QueryContext(ctx, stmt)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return fail(err)
	}
	result.Columns, result.Rows = make([]QueryColumn, len(types)), make([][]Value, 0, min(max(int(request.MaxRows), 1), 1024))
	metas, raw, targets := make([]columnMeta, len(types)), make([]any, len(types)), make([]any, len(types))
	for i, c := range types {
		result.Columns[i], metas[i], targets[i] = QueryColumn{Name: c.Name(), DataType: resultType(c)}, newColumnMeta(c), &raw[i]
	}
	for rows.Next() {
		if uint32(len(result.Rows)) >= request.MaxRows {
			result.Truncated = true
			break
		}
		if err := rows.Scan(targets...); err != nil {
			return fail(err)
		}
		row := make([]Value, len(types))
		for i, v := range raw {
			row[i] = cellWithMeta(v, metas[i])
		}
		result.Rows = append(result.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	rows.Close()
	if needsCharsetForms(result.Columns) {
		if forms := charsetForms(ctx, s, stmt); len(forms) == len(result.Columns) {
			for i := range result.Columns {
				result.Columns[i].DataType = nationalType(result.Columns[i].DataType, forms[i])
			}
		}
	}
	return finish()
}

const describeForms = `DECLARE
  c INTEGER := DBMS_SQL.OPEN_CURSOR; n INTEGER; d DBMS_SQL.DESC_TAB2; r VARCHAR2(4000);
BEGIN
  DBMS_SQL.PARSE(c, :1, DBMS_SQL.NATIVE); DBMS_SQL.DESCRIBE_COLUMNS2(c, n, d);
  FOR i IN 1 .. n LOOP r := r || NVL(d(i).col_charsetform, 0); END LOOP;
  DBMS_SQL.CLOSE_CURSOR(c); :2 := r;
EXCEPTION WHEN OTHERS THEN
  IF DBMS_SQL.IS_OPEN(c) THEN DBMS_SQL.CLOSE_CURSOR(c); END IF; :2 := NULL;
END;`

func needsCharsetForms(cols []QueryColumn) bool {
	for _, c := range cols {
		if strings.HasPrefix(c.DataType, "VARCHAR2") || strings.HasPrefix(c.DataType, "CHAR") || c.DataType == "CLOB" {
			return true
		}
	}
	return false
}

var trailingPageClause = regexp.MustCompile(`(?is)\s+OFFSET\s+\d+\s+ROWS\s+FETCH\s+NEXT\s+\d+\s+ROWS\s+ONLY\s*$`)

func charsetForms(ctx context.Context, s *session, stmt string) []int {
	key := trailingPageClause.ReplaceAllString(strings.TrimSpace(stmt), "")
	s.mu.Lock()
	if cached, ok := s.charsetCache[key]; ok {
		s.mu.Unlock()
		return cached
	}
	s.mu.Unlock()
	var forms sql.NullString
	if _, err := s.on().ExecContext(ctx, describeForms, stmt, goora.Out{Dest: &forms, Size: 4000}); err != nil || !forms.Valid {
		return nil
	}
	out := make([]int, len(forms.String))
	for i, c := range forms.String {
		out[i] = int(c - '0')
	}
	s.mu.Lock()
	if len(s.charsetCache) >= 256 {
		clear(s.charsetCache)
	}
	s.charsetCache[key] = out
	s.mu.Unlock()
	return out
}

func nationalType(name string, form int) string {
	if form != 2 {
		return name
	}
	for _, p := range []string{"VARCHAR2", "CHAR", "CLOB"} {
		if rest, ok := strings.CutPrefix(name, p); ok {
			return "N" + p + rest
		}
	}
	return name
}

func (d *OracleDriver) SetAutoCommit(id string, on bool) error {
	_, err := withSession(d, id, func(s *session) (struct{}, error) {
		if on {
			if err := s.end(true); err != nil {
				return struct{}{}, queryError(err, "")
			}
		}
		s.mu.Lock()
		s.autoCommit = on
		s.mu.Unlock()
		return struct{}{}, nil
	})
	return err
}

func (d *OracleDriver) endTx(id string, commit bool) error {
	_, err := withSession(d, id, func(s *session) (struct{}, error) {
		if err := s.end(commit); err != nil {
			return struct{}{}, queryError(err, "")
		}
		return struct{}{}, nil
	})
	return err
}

func (d *OracleDriver) Commit(id string) error   { return d.endTx(id, true) }
func (d *OracleDriver) Rollback(id string) error { return d.endTx(id, false) }

func (d *OracleDriver) CancelQuery(id, query string) error {
	d.lock.Lock()
	cancel, ok := d.running[queryKey{id, query}]
	d.lock.Unlock()
	if !ok {
		return &DatabaseError{Code: "unknownQuery", Query: query}
	}
	cancel()
	return nil
}

func (d *OracleDriver) DescribeDetails(id, schema, table string) (TableDetails, error) {
	return withSession(d, id, func(s *session) (TableDetails, error) { return details(s, schema, table) })
}
func (d *OracleDriver) ListObjects(id, schema string) ([]SchemaObject, error) {
	return withSession(d, id, func(s *session) ([]SchemaObject, error) { return listObjects(s, schema) })
}
func (d *OracleDriver) ExportDDL(id, schema, kind, name string) (ExportedDdl, error) {
	return withSession(d, id, func(s *session) (ExportedDdl, error) { return exportDDL(s, schema, kind, name) })
}
func (d *OracleDriver) ObjectDDL(id, schema, name string) (string, error) {
	return withSession(d, id, func(s *session) (string, error) { return objectDDL(s, schema, name) })
}
