package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// fake answers schemas and holds a query until it is cancelled.
type fake struct {
	OracleDriver
	cancelled chan struct{}
}

func (f *fake) Connect(_ ConnectionConfig, password *string) (ConnectionSummary, error) {
	if password == nil || *password != "pw" {
		return ConnectionSummary{}, &DatabaseError{Code: "authenticationFailed"}
	}
	return ConnectionSummary{ID: "c1", Kind: "oracle"}, nil
}
func (f *fake) ListSchemas(string) ([]SchemaInfo, error)       { return []SchemaInfo{{Name: "HR"}}, nil }
func (f *fake) ListTables(string, string) ([]TableInfo, error) { return []TableInfo{}, nil }
func (f *fake) Disconnect(string) error                        { return nil }
func (f *fake) ExecuteQuery(_ string, r QueryRequest) (QueryResult, error) {
	select {
	case <-f.cancelled:
		return QueryResult{}, &DatabaseError{Code: "cancelled", Query: r.QueryID}
	case <-time.After(5 * time.Second):
		return QueryResult{}, internalError("never cancelled")
	}
}
func (f *fake) CancelQuery(string, string) error { close(f.cancelled); return nil }

// served runs Serve over pipes; send writes a request line, and responses
// come back by id.
func served(t *testing.T) (send func(string), receive func() map[uint64]json.RawMessage) {
	inRead, inWrite := io.Pipe()
	outRead, outWrite := io.Pipe()
	go Serve(&fake{cancelled: make(chan struct{})}, "9.9.9", inRead, outWrite)
	t.Cleanup(func() { inWrite.Close() })
	lines := bufio.NewReader(outRead)
	send = func(line string) { inWrite.Write([]byte(line + "\n")) }
	receive = func() map[uint64]json.RawMessage {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var r struct{ ID uint64 }
		json.Unmarshal(line, &r)
		return map[uint64]json.RawMessage{r.ID: line}
	}
	return
}

func TestCallsAndErrorsCrossTheProcessBoundary(t *testing.T) {
	send, receive := served(t)
	cases := []struct{ request, response string }{
		{`{"id":1,"op":"hello"}`, `{"id":1,"ok":{"kind":"oracle","apiVersion":"0.1.2","driverVersion":"9.9.9"}}`},
		{`{"id":2,"op":"connect","config":{"kind":"oracle","host":"h","port":1521,"serviceName":"s","user":"u"},"password":"pw"}`,
			`{"id":2,"ok":{"id":"c1","kind":"oracle","serverVersion":null}}`},
		{`{"id":3,"op":"connect","config":{"kind":"oracle","host":"h","port":1521,"serviceName":"s","user":"u"},"password":"bad"}`,
			`{"id":3,"error":{"code":"authenticationFailed"}}`},
		{`{"id":4,"op":"listSchemas","connection":"c1"}`, `{"id":4,"ok":[{"name":"HR"}]}`},
		{`{"id":5,"op":"listTables","connection":"c1","schema":"HR"}`, `{"id":5,"ok":[]}`},
		{`{"id":6,"op":"disconnect","connection":"c1"}`, `{"id":6,"ok":null}`},
		{`{"id":7,"op":"nope"}`, `{"id":7,"error":{"code":"unsupported","kind":"oracle","operation":"nope"}}`},
	}
	for _, c := range cases {
		send(c.request)
		for id, got := range receive() {
			want := c.response
			if !strings.Contains(want, `"id":`+itoa(id)+`,`) || strings.TrimSpace(string(got)) != want {
				t.Errorf("%s:\n got %s\nwant %s", c.request, got, want)
			}
		}
	}
}

func itoa(n uint64) string { b, _ := json.Marshal(n); return string(b) }

func TestACancelReachesARunningQuery(t *testing.T) {
	send, receive := served(t)
	send(`{"id":1,"op":"executeQuery","connection":"c1","request":{"queryId":"q","sql":"select 1 from dual","maxRows":1}}`)
	time.Sleep(50 * time.Millisecond)
	send(`{"id":2,"op":"cancelQuery","connection":"c1","query":"q"}`)
	got := map[uint64]string{}
	for range 2 {
		for id, line := range receive() {
			got[id] = strings.TrimSpace(string(line))
		}
	}
	if got[1] != `{"id":1,"error":{"code":"cancelled","query":"q"}}` || got[2] != `{"id":2,"ok":null}` {
		t.Fatal(got)
	}
}

func TestValuesSerializeAsTheAPIsEnum(t *testing.T) {
	line, _ := json.Marshal([]Value{{Type: "null"}, {Type: "int", Value: int64(1)}, {Type: "text", Value: "a"}, {Type: "bytes", Value: []int{1, 2}}})
	if string(line) != `[{"type":"null"},{"type":"int","value":1},{"type":"text","value":"a"},{"type":"bytes","value":[1,2]}]` {
		t.Fatal(string(line))
	}
}

func TestReadsAndMutations(t *testing.T) {
	for _, s := range []string{"select 1 from dual", "  -- c\n SELECT * FROM t", "/* a */ /* b */with x as (select 1 from dual) select * from x", "(select 1 from dual)", "explain plan for select 1 from dual"} {
		if isMutation(s) {
			t.Errorf("read: %q", s)
		}
	}
	for _, s := range []string{"insert into t values (1)", "UPDATE t SET a = 1", "drop table t", "begin null; end;", "", "-- only a comment", "selectx 1"} {
		if !isMutation(s) {
			t.Errorf("mutation: %q", s)
		}
	}
	if returnsRows("explain plan for select 1 from dual") || !returnsRows("with x as (select 1 from dual) select * from x") {
		t.Error("returnsRows")
	}
}

func TestStripsSQLTerminatorsButKeepsPLSQL(t *testing.T) {
	if got := stripTerminator("select 1 from dual;  "); got != "select 1 from dual" {
		t.Error(got)
	}
	if got := stripTerminator("begin null; end;"); got != "begin null; end;" {
		t.Error(got)
	}
}

func TestFormatsColumnTypesLikeDDL(t *testing.T) {
	n := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	none := sql.NullInt64{}
	for _, c := range []struct {
		got, want string
	}{
		{columnType("VARCHAR2", n(20), none, none), "VARCHAR2(20)"},
		{columnType("NUMBER", none, n(8), n(2)), "NUMBER(8,2)"},
		{columnType("NUMBER", none, n(6), n(0)), "NUMBER(6)"},
		{columnType("NUMBER", none, none, n(0)), "INTEGER"},
		{columnType("NUMBER", none, none, none), "NUMBER"},
		{columnType("DATE", n(0), none, none), "DATE"},
	} {
		if c.got != c.want {
			t.Errorf("got %s want %s", c.got, c.want)
		}
	}
}

func TestNationalCharsetTypesAreNamed(t *testing.T) {
	for _, c := range []struct {
		name string
		form int
		want string
	}{
		{"VARCHAR2(32)", 2, "NVARCHAR2(32)"}, {"VARCHAR2(32)", 1, "VARCHAR2(32)"},
		{"CHAR(1)", 2, "NCHAR(1)"}, {"CLOB", 2, "NCLOB"}, {"NUMBER(20)", 2, "NUMBER(20)"},
	} {
		if got := nationalType(c.name, c.form); got != c.want {
			t.Errorf("%s/%d: %s", c.name, c.form, got)
		}
	}
	if needsCharsetForms([]QueryColumn{{DataType: "NUMBER"}, {DataType: "DATE"}}) || !needsCharsetForms([]QueryColumn{{DataType: "VARCHAR2(1)"}}) {
		t.Error("needsCharsetForms")
	}
}

func TestRecognizesTheSystemsNotNullChecks(t *testing.T) {
	if !isNotNullCheck(`"NAME" IS NOT NULL`) || isNotNullCheck(`STATUS IN ('A', 'B')`) || isNotNullCheck(`"A" IS NOT NULL AND "B" > 0`) {
		t.Error("isNotNullCheck")
	}
	if c, ok := unquotedColumn(`"CREATED_AT"`); !ok || c != "CREATED_AT" {
		t.Error(c)
	}
	if _, ok := unquotedColumn(`UPPER("NAME")`); ok {
		t.Error("expression")
	}
}

func TestRejectsBadConfigBeforeTheNetwork(t *testing.T) {
	pw := "x"
	good := ConnectionConfig{Kind: "oracle", Host: "db", Port: 1521, ServiceName: "orcl", User: "u"}
	for _, c := range []ConnectionConfig{
		{Kind: "postgres", Host: "db", Port: 1, ServiceName: "s", User: "u"},
		{Kind: "oracle", Host: " ", Port: 1521, ServiceName: "s", User: "u"},
		{Kind: "oracle", Host: "db", Port: 0, ServiceName: "s", User: "u"},
	} {
		if _, err := NewOracleDriver().Connect(c, &pw); err == nil || err.(*DatabaseError).Code != "invalidConfig" {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if _, err := connectURL(good, nil); err == nil {
		t.Error("password is required")
	}
	sid := good
	sid.ConnectBy = "sid"
	if url, _ := connectURL(sid, &pw); !strings.Contains(url, "SID=orcl") {
		t.Error(url)
	}
	tlsCfg := good
	tlsCfg.SSLMode = "require"
	if url, _ := connectURL(tlsCfg, &pw); !strings.Contains(url, "SSL=enable") {
		t.Error(url)
	}
	if _, err := NewOracleDriver().ListSchemas("nope"); err.(*DatabaseError).Code != "unknownConnection" {
		t.Error(err)
	}
}

func TestManifestVersionMatches(t *testing.T) {
	data, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct{ Version, APIVersion string }
	json.Unmarshal(data, &manifest)
	if manifest.Version != DriverVersion || manifest.APIVersion != APIVersion {
		t.Fatalf("manifest %+v, driver %s api %s", manifest, DriverVersion, APIVersion)
	}
}

// TestReadOnlyAgainstARealDatabase creates and changes nothing. Set
// DOCKLET_ORACLE_TEST_HOST, _PORT, _SERVICE (or _SID), _USER, _PASSWORD.
func TestReadOnlyAgainstARealDatabase(t *testing.T) {
	env := func(name string) string { return os.Getenv("DOCKLET_ORACLE_TEST_" + name) }
	if env("HOST") == "" {
		t.Skip("DOCKLET_ORACLE_TEST_HOST is not set")
	}
	port := 1521
	json.Unmarshal([]byte(env("PORT")), &port)
	config := ConnectionConfig{Kind: "oracle", Host: env("HOST"), Port: port, ServiceName: env("SERVICE"), User: env("USER")}
	if env("SID") != "" {
		config.ServiceName, config.ConnectBy = env("SID"), "sid"
	}
	password := env("PASSWORD")
	d := NewOracleDriver()

	tested, err := d.TestConnection(config, &password)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("server: %v", *tested.ServerVersion)
	summary, err := d.Connect(config, &password)
	if err != nil {
		t.Fatal(err)
	}
	id, user := summary.ID, strings.ToUpper(config.User)
	defer d.Disconnect(id)

	schemas, err := d.ListSchemas(id)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range schemas {
		found = found || s.Name == user
	}
	if !found {
		t.Fatalf("own schema not in %v", schemas)
	}
	tables, err := d.ListTables(id, user)
	if err != nil {
		t.Fatal(err)
	}
	views, err := d.ListViews(id, user)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d schemas, %d tables, %d views", user, len(schemas), len(tables), len(views))

	table := env("TABLE")
	if table == "" && len(tables) > 0 {
		table = tables[0].Name
	}
	if table != "" {
		description, err := d.DescribeTable(id, user, table)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range description.Columns {
			t.Logf("  %s %s pk=%v null=%v", c.Name, c.DataType, c.PrimaryKey, c.Nullable)
		}
		page, err := d.ExecuteQuery(id, QueryRequest{QueryID: "page", SQL: "SELECT *\nFROM " + user + "." + table + "\nORDER BY 1 DESC\nOFFSET 0 ROWS FETCH NEXT 50 ROWS ONLY", MaxRows: 50})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Columns) != len(description.Columns) {
			t.Fatalf("page columns %d, table %d", len(page.Columns), len(description.Columns))
		}
		if len(page.Rows) > 0 {
			line, _ := json.Marshal(page.Rows[0])
			t.Logf("  first row: %s", line)
		}
		for i, c := range page.Columns {
			t.Logf("  result column %s %s", c.Name, c.DataType)
			if want := description.Columns[i].DataType; strings.HasPrefix(want, "NVARCHAR2") && c.DataType != want {
				t.Errorf("result column %s is %s, table says %s", c.Name, c.DataType, want)
			}
		}
		count, err := d.ExecuteQuery(id, QueryRequest{QueryID: "count", SQL: "SELECT COUNT(*) FROM " + user + "." + table, MaxRows: 1})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("  rows: %v", count.Rows[0][0].Value)

		details, err := d.DescribeDetails(id, user, table)
		if err != nil {
			t.Fatal(err)
		}
		line, _ := json.Marshal(details)
		t.Logf("  details: %.600s", line)
		ddl, err := d.ObjectDDL(id, user, table)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("  ddl: %.300s", ddl)
	}

	result, err := d.ExecuteQuery(id, QueryRequest{QueryID: "read", SQL: "select level as n, 'row ' || level as label, sysdate as at, null as nothing, 1.5 as half, systimestamp as ts from dual connect by level <= 5;", MaxRows: 3})
	if err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(result)
	t.Logf("read: %s", line)
	if len(result.Rows) != 3 || !result.Truncated || result.Rows[0][1] != (Value{Type: "text", Value: "row 1"}) || result.Rows[0][3].Type != "null" {
		t.Fatal("read result")
	}
	if _, err := d.ExecuteQuery(id, QueryRequest{QueryID: "blocked", SQL: "delete from dual", MaxRows: 1}); err.(*DatabaseError).Code != "mutationNotConfirmed" {
		t.Fatal(err)
	}

	// A cancel stops a long query.
	done := make(chan error, 1)
	go func() {
		_, err := d.ExecuteQuery(id, QueryRequest{QueryID: "slow", SQL: "select count(*) from all_objects a, all_objects b, all_objects c", MaxRows: 1})
		done <- err
	}()
	time.Sleep(1500 * time.Millisecond)
	if err := d.CancelQuery(id, "slow"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if e, ok := err.(*DatabaseError); !ok || e.Code != "cancelled" {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the cancel did not stop the query")
	}
	// The session still works after.
	if _, err := d.ExecuteQuery(id, QueryRequest{QueryID: "after", SQL: "select 1 from dual", MaxRows: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestTransactionStatementsAreRecognized(t *testing.T) {
	for sql, want := range map[string]string{
		"commit": "commit", "COMMIT WORK;": "commit", "rollback": "rollback", "ROLLBACK WORK": "rollback",
		"rollback to savepoint a": "", "ROLLBACK WORK TO a": "", "select 1 from dual": "", "": "",
	} {
		if got := transactionControl(sql); got != want {
			t.Errorf("transactionControl(%q) = %q, want %q", sql, got, want)
		}
	}
	for sql, want := range map[string]bool{
		"create table t (a int)": true, "  /* x */ ALTER TABLE t ADD b INT": true, "truncate table t": true,
		"insert into t values (1)": false, "begin null; end;": false, "select 1 from dual": false,
	} {
		if got := isDDL(sql); got != want {
			t.Errorf("isDDL(%q) = %v, want %v", sql, got, want)
		}
	}
}

// Manual commit against a real database, on a table named by
// DOCKLET_ORACLE_TEST_TX_TABLE: a DELETE of all its rows is seen by its own
// session only, and is rolled back. The table's rows are left as they were.
func TestManualCommitRollsBackAgainstARealDatabase(t *testing.T) {
	env := func(name string) string { return os.Getenv("DOCKLET_ORACLE_TEST_" + name) }
	table := env("TX_TABLE")
	if env("HOST") == "" || table == "" {
		t.Skip("DOCKLET_ORACLE_TEST_HOST or DOCKLET_ORACLE_TEST_TX_TABLE is not set")
	}
	port := 1521
	json.Unmarshal([]byte(env("PORT")), &port)
	config := ConnectionConfig{Kind: "oracle", Host: env("HOST"), Port: port, ServiceName: env("SERVICE"), User: env("USER")}
	if env("SID") != "" {
		config.ServiceName, config.ConnectBy = env("SID"), "sid"
	}
	password := env("PASSWORD")
	d := NewOracleDriver()
	connect := func() string {
		summary, err := d.Connect(config, &password)
		if err != nil {
			t.Fatal(err)
		}
		return summary.ID
	}
	id, other := connect(), connect()
	defer d.Disconnect(id)
	defer d.Disconnect(other)
	count := func(session string) string {
		r, err := d.ExecuteQuery(session, QueryRequest{QueryID: "c", SQL: "SELECT COUNT(*) FROM " + table, MaxRows: 1})
		if err != nil {
			t.Fatal(err)
		}
		v, _ := json.Marshal(r.Rows[0][0])
		return string(v)
	}
	before := count(id)
	if err := d.SetAutoCommit(id, false); err != nil {
		t.Fatal(err)
	}
	deleted, err := d.ExecuteQuery(id, QueryRequest{QueryID: "d", SQL: "DELETE FROM " + table, MaxRows: 1, AllowMutation: true})
	if err != nil {
		t.Fatal(err)
	}
	if !deleted.InTransaction {
		t.Fatal("a DELETE in manual commit should leave a transaction open")
	}
	if got := count(other); got != before {
		t.Fatalf("another session saw %s rows before the commit, want %s", got, before)
	}
	if err := d.Rollback(id); err != nil {
		t.Fatal(err)
	}
	if got := count(id); got != before {
		t.Fatalf("after rollback: %s rows, want %s", got, before)
	}
	r, _ := d.ExecuteQuery(id, QueryRequest{QueryID: "s", SQL: "SELECT 1 FROM dual", MaxRows: 1})
	if r.InTransaction {
		t.Fatal("rollback should end the transaction")
	}
}

func TestPLSQLKeepsItsTerminator(t *testing.T) {
	cases := map[string]string{
		"SELECT 1 FROM dual;": "SELECT 1 FROM dual",
		"BEGIN NULL; END;":    "BEGIN NULL; END;",
		"create or replace procedure p as begin null; end;":      "create or replace procedure p as begin null; end;",
		"CREATE OR REPLACE EDITIONABLE PACKAGE BODY k AS END k;": "CREATE OR REPLACE EDITIONABLE PACKAGE BODY k AS END k;",
		"CREATE TABLE t (a NUMBER);":                             "CREATE TABLE t (a NUMBER)",
		"CREATE OR REPLACE VIEW v AS SELECT 1 a FROM dual;":      "CREATE OR REPLACE VIEW v AS SELECT 1 a FROM dual",
	}
	for in, want := range cases {
		if got := stripTerminator(in); got != want {
			t.Errorf("stripTerminator(%q) = %q, want %q", in, got, want)
		}
	}
}

// Read-only: lists the test user's objects and exports each table's DDL.
func TestExportListsObjectsAndDDLAgainstARealDatabase(t *testing.T) {
	env := func(name string) string { return os.Getenv("DOCKLET_ORACLE_TEST_" + name) }
	if env("HOST") == "" {
		t.Skip("DOCKLET_ORACLE_TEST_HOST is not set")
	}
	port := 1521
	json.Unmarshal([]byte(env("PORT")), &port)
	config := ConnectionConfig{Kind: "oracle", Host: env("HOST"), Port: port, ServiceName: env("SERVICE"), User: env("USER")}
	if env("SID") != "" {
		config.ServiceName, config.ConnectBy = env("SID"), "sid"
	}
	password := env("PASSWORD")
	d := NewOracleDriver()
	summary, err := d.Connect(config, &password)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Disconnect(summary.ID)
	schema := strings.ToUpper(env("USER"))
	objects, err := d.ListObjects(summary.ID, schema)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, o := range objects {
		kinds[o.Kind]++
	}
	t.Logf("%d objects: %v", len(objects), kinds)
	exported := 0
	for _, o := range objects {
		if exported == 5 {
			break
		}
		ddl, err := d.ExportDDL(summary.ID, schema, o.Kind, o.Name)
		if err != nil {
			t.Fatalf("%s %s: %v", o.Kind, o.Name, err)
		}
		if o.Kind == "TABLE" && strings.Contains(ddl.DDL, "FOREIGN KEY") {
			t.Errorf("%s: foreign keys should come apart:\n%s", o.Name, ddl.DDL)
		}
		if !strings.HasPrefix(strings.TrimSpace(ddl.DDL), "CREATE") {
			t.Errorf("%s %s: %q", o.Kind, o.Name, ddl.DDL[:min(80, len(ddl.DDL))])
		}
		exported++
	}
	// The table tab's DDL still has its foreign keys inline.
	if _, err := d.ObjectDDL(summary.ID, schema, "NOPE_NOT_THERE"); err == nil {
		t.Error("a missing table should fail")
	}
}
