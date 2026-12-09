// The Oracle driver, on go-ora: Oracle's network protocol in pure Go, so no
// Oracle client is needed and one driver reaches Oracle 10.2 to 23ai.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	goora "github.com/sijms/go-ora/v2"
)

const connectTimeout = 20 * time.Second

// session is one open connection: a single Oracle session, so what a
// statement sets (DBMS_METADATA transforms, NLS) holds for the next.
type session struct {
	db   *sql.DB
	conn *sql.Conn
}

type OracleDriver struct {
	lock     sync.Mutex
	sessions map[string]*session
	// The running queries: their connection and how to stop them.
	running map[string]runningQuery
	next    atomic.Uint64
}

type runningQuery struct {
	connection string
	cancel     context.CancelFunc
}

func NewOracleDriver() *OracleDriver {
	return &OracleDriver{sessions: map[string]*session{}, running: map[string]runningQuery{}}
}

// connectURL checks the config and makes go-ora's URL of it.
func connectURL(config ConnectionConfig, password *string) (string, error) {
	if config.Kind != "oracle" {
		return "", invalidConfig(fmt.Sprintf("expected an Oracle config, got %s", config.Kind))
	}
	for _, field := range []struct{ name, value string }{
		{"host", config.Host}, {"service name", config.ServiceName}, {"user", config.User},
	} {
		if strings.TrimSpace(field.value) == "" {
			return "", invalidConfig(field.name + " is required")
		}
	}
	if config.Port <= 0 || config.Port > 65535 {
		return "", invalidConfig("port is required")
	}
	if password == nil {
		return "", invalidConfig("password is required")
	}
	host, name := strings.TrimSpace(config.Host), strings.TrimSpace(config.ServiceName)
	if config.ConnectBy == "sid" {
		return goora.BuildUrl(host, config.Port, "", config.User, *password, map[string]string{"SID": name}), nil
	}
	return goora.BuildUrl(host, config.Port, name, config.User, *password, nil), nil
}

func open(config ConnectionConfig, password *string) (*session, error) {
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
	return &session{db: db, conn: conn}, nil
}

func (s *session) close() error {
	s.conn.Close()
	return s.db.Close()
}

// strings answers a query's first column.
func (s *session) strings(query string, args ...any) ([]string, error) {
	rows, err := s.text(query, args...)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row[0].String)
	}
	return out, nil
}

// text answers a query with every value as text (dates through TO_CHAR).
func (s *session) text(query string, args ...any) ([][]sql.NullString, error) {
	rows, err := s.conn.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, queryError(err, "")
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, queryError(err, "")
	}
	out := [][]sql.NullString{}
	for rows.Next() {
		row := make([]sql.NullString, len(columns))
		targets := make([]any, len(columns))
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
	for _, query := range []string{
		"SELECT banner FROM v$version WHERE ROWNUM = 1",
		"SELECT product || ' ' || version FROM product_component_version WHERE product LIKE 'Oracle%' AND ROWNUM = 1",
	} {
		if found, err := s.strings(query); err == nil && len(found) > 0 && strings.TrimSpace(found[0]) != "" {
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

func (d *OracleDriver) Check() (string, error) {
	return "纯 Go 实现（go-ora），无需 Oracle Instant Client", nil
}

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
	d.lock.Unlock()
	if !ok {
		return &DatabaseError{Code: "unknownConnection", Connection: id}
	}
	if err := s.close(); err != nil {
		return connectError(err)
	}
	return nil
}

// Schemas Oracle itself maintains, for databases older than 12c, whose
// ALL_USERS has no ORACLE_MAINTAINED.
const oracleSchemas = `'SYS','SYSTEM','OUTLN','DBSNMP','APPQOSSYS','WMSYS','EXFSYS','CTXSYS','XDB','ANONYMOUS',
'ORDSYS','ORDDATA','ORDPLUGINS','SI_INFORMTN_SCHEMA','MDSYS','OLAPSYS','MDDATA','SPATIAL_WFS_ADMIN_USR',
'SPATIAL_CSW_ADMIN_USR','SYSMAN','MGMT_VIEW','APEX_PUBLIC_USER','FLOWS_FILES','DIP','ORACLE_OCM',
'XS$NULL','OWBSYS','OWBSYS_AUDIT','DVSYS','DVF','LBACSYS','AUDSYS','GSMADMIN_INTERNAL','OJVMSYS'`

func (d *OracleDriver) ListSchemas(id string) ([]SchemaInfo, error) {
	s, err := d.session(id)
	if err != nil {
		return nil, err
	}
	// Users created for applications, plus the session's own schema.
	names, err := s.strings(`SELECT username FROM all_users
		WHERE oracle_maintained = 'N' OR username = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA')
		ORDER BY username`)
	if e, ok := err.(*DatabaseError); ok && e.SQLState != nil && *e.SQLState == "ORA-00904" {
		names, err = s.strings(`SELECT username FROM all_users
			WHERE username NOT IN (` + oracleSchemas + `) AND username NOT LIKE 'APEX_%'
			   OR username = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA')
			ORDER BY username`)
	}
	if err != nil {
		return nil, err
	}
	out := make([]SchemaInfo, 0, len(names))
	for _, name := range names {
		out = append(out, SchemaInfo{Name: name})
	}
	return out, nil
}

func (d *OracleDriver) objects(id, schema, kind, query string) ([]TableInfo, error) {
	s, err := d.session(id)
	if err != nil {
		return nil, err
	}
	names, err := s.strings(query, schema)
	if err != nil {
		return nil, err
	}
	out := make([]TableInfo, 0, len(names))
	for _, name := range names {
		out = append(out, TableInfo{Schema: schema, Name: name, Kind: kind})
	}
	return out, nil
}

func (d *OracleDriver) ListTables(id, schema string) ([]TableInfo, error) {
	return d.objects(id, schema, "table", `SELECT table_name FROM all_tables
		WHERE owner = :1 AND nested = 'NO' AND secondary = 'N' AND dropped = 'NO'
		ORDER BY table_name`)
}

func (d *OracleDriver) ListViews(id, schema string) ([]TableInfo, error) {
	return d.objects(id, schema, "view", "SELECT view_name FROM all_views WHERE owner = :1 ORDER BY view_name")
}

func (d *OracleDriver) DescribeTable(id, schema, table string) (TableDescription, error) {
	s, err := d.session(id)
	if err != nil {
		return TableDescription{}, err
	}
	rows, err := s.conn.QueryContext(context.Background(), `
		SELECT c.column_name, c.data_type, c.char_length, c.data_precision, c.data_scale,
		       c.nullable, c.data_default,
		       CASE WHEN pk.column_name IS NULL THEN 0 ELSE 1 END, cm.comments
		FROM all_tab_columns c
		LEFT JOIN all_col_comments cm ON cm.owner = c.owner
		    AND cm.table_name = c.table_name AND cm.column_name = c.column_name
		LEFT JOIN (
		    SELECT cc.owner, cc.table_name, cc.column_name
		    FROM all_constraints k
		    JOIN all_cons_columns cc ON cc.owner = k.owner AND cc.constraint_name = k.constraint_name
		    WHERE k.constraint_type = 'P'
		) pk ON pk.owner = c.owner AND pk.table_name = c.table_name AND pk.column_name = c.column_name
		WHERE c.owner = :1 AND c.table_name = :2
		ORDER BY c.column_id`, schema, table)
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
			primaryKey                   int64
		)
		if err := rows.Scan(&name, &dataType, &charLength, &precision, &scale, &nullable, &defaultValue, &primaryKey, &comment); err != nil {
			return TableDescription{}, queryError(err, "")
		}
		column := ColumnInfo{
			Name:       name,
			DataType:   columnType(dataType, charLength, precision, scale),
			Nullable:   nullable == "Y",
			PrimaryKey: primaryKey == 1,
		}
		if defaultValue.Valid {
			trimmed := strings.TrimSpace(defaultValue.String)
			column.DefaultValue = &trimmed
		}
		if comment.Valid && strings.TrimSpace(comment.String) != "" {
			column.Comment = &comment.String
		}
		columns = append(columns, column)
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
	d.lock.Lock()
	d.running[request.QueryID] = runningQuery{connection: id, cancel: cancel}
	d.lock.Unlock()
	defer func() {
		d.lock.Lock()
		delete(d.running, request.QueryID)
		d.lock.Unlock()
		cancel()
	}()
	return run(ctx, s, request)
}

func run(ctx context.Context, s *session, request QueryRequest) (QueryResult, error) {
	started := time.Now()
	statement := stripTerminator(request.SQL)
	result := QueryResult{QueryID: request.QueryID, Columns: []QueryColumn{}, Rows: [][]Value{}}
	fail := func(err error) (QueryResult, error) { return QueryResult{}, queryError(err, request.QueryID) }

	if !returnsRows(statement) {
		done, err := s.conn.ExecContext(ctx, statement)
		if err != nil {
			return fail(err)
		}
		if !isPLSQL(statement) {
			if affected, err := done.RowsAffected(); err == nil {
				result.RowsAffected = &affected
			}
		}
		result.ElapsedMs = time.Since(started).Milliseconds()
		return result, nil
	}

	rows, err := s.conn.QueryContext(ctx, statement)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return fail(err)
	}
	for _, column := range types {
		result.Columns = append(result.Columns, QueryColumn{Name: column.Name(), DataType: resultType(column)})
	}
	raw := make([]any, len(types))
	targets := make([]any, len(types))
	for i := range raw {
		targets[i] = &raw[i]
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
		for i, value := range raw {
			row[i] = cell(value, types[i])
		}
		result.Rows = append(result.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	rows.Close()
	result.ElapsedMs = time.Since(started).Milliseconds()
	if needsCharsetForms(result.Columns) {
		if forms := charsetForms(ctx, s, statement); len(forms) == len(result.Columns) {
			for i := range result.Columns {
				result.Columns[i].DataType = nationalType(result.Columns[i].DataType, forms[i])
			}
		}
	}
	return result, nil
}

// describeForms answers each column's charset form (1 database, 2 national)
// as digits. DBMS_SQL only parses the query, it does not run it. DESC_TAB2:
// DESC_TAB's names stop at 32 bytes, and 12.2+ allows 128.
const describeForms = `DECLARE
  c INTEGER := DBMS_SQL.OPEN_CURSOR;
  n INTEGER;
  d DBMS_SQL.DESC_TAB2;
  r VARCHAR2(4000);
BEGIN
  DBMS_SQL.PARSE(c, :1, DBMS_SQL.NATIVE);
  DBMS_SQL.DESCRIBE_COLUMNS2(c, n, d);
  FOR i IN 1 .. n LOOP
    r := r || NVL(d(i).col_charsetform, 0);
  END LOOP;
  DBMS_SQL.CLOSE_CURSOR(c);
  :2 := r;
EXCEPTION WHEN OTHERS THEN
  IF DBMS_SQL.IS_OPEN(c) THEN DBMS_SQL.CLOSE_CURSOR(c); END IF;
  :2 := NULL;
END;`

// needsCharsetForms: go-ora cannot tell VARCHAR2 from NVARCHAR2 (nor CHAR
// from NCHAR, CLOB from NCLOB); only those columns need asking.
func needsCharsetForms(columns []QueryColumn) bool {
	for _, c := range columns {
		if strings.HasPrefix(c.DataType, "VARCHAR2") || strings.HasPrefix(c.DataType, "CHAR") || c.DataType == "CLOB" {
			return true
		}
	}
	return false
}

// charsetForms: nothing when the description fails (no DBMS_SQL, ...),
// which leaves the names as go-ora gave them.
func charsetForms(ctx context.Context, s *session, statement string) []int {
	var forms sql.NullString
	// go-ora needs an output string's buffer size.
	if _, err := s.conn.ExecContext(ctx, describeForms, statement, goora.Out{Dest: &forms, Size: 4000}); err != nil || !forms.Valid {
		return nil
	}
	out := make([]int, len(forms.String))
	for i, c := range forms.String {
		out[i] = int(c - '0')
	}
	return out
}

// nationalType: the national-charset name of a type, for form 2.
func nationalType(name string, form int) string {
	if form != 2 {
		return name
	}
	for _, prefix := range []string{"VARCHAR2", "CHAR", "CLOB"} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			return "N" + prefix + rest
		}
	}
	return name
}

func (d *OracleDriver) CancelQuery(id, query string) error {
	d.lock.Lock()
	running, ok := d.running[query]
	d.lock.Unlock()
	if !ok || running.connection != id {
		return &DatabaseError{Code: "unknownQuery", Query: query}
	}
	running.cancel()
	return nil
}

func (d *OracleDriver) DescribeDetails(id, schema, table string) (TableDetails, error) {
	s, err := d.session(id)
	if err != nil {
		return TableDetails{}, err
	}
	return details(s, schema, table)
}

func (d *OracleDriver) ObjectDDL(id, schema, name string) (string, error) {
	s, err := d.session(id)
	if err != nil {
		return "", err
	}
	return objectDDL(s, schema, name)
}
