package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"strings"
	"testing"
)

func TestPropertyOracleStatementGuardAndPLSQL(t *testing.T) {
	rng := rand.New(rand.NewSource(0xD0C41E701))
	prefixes := []string{"", "\xef\xbb\xbf", "  \t\n ", "-- leading\n", "/* block */ "}
	dmls := []string{"DROP TABLE t", "DELETE FROM t", "INSERT INTO t VALUES (1)", "UPDATE t SET a = 1", "MERGE INTO t USING s ON (1=1) WHEN MATCHED THEN UPDATE SET a=1"}
	units := []string{"PROCEDURE", "FUNCTION", "PACKAGE", "PACKAGE BODY", "TRIGGER", "TYPE", "TYPE BODY", "LIBRARY"}
	mods := []string{"", "OR REPLACE ", "OR REPLACE EDITIONABLE ", "OR REPLACE FORCE ", "OR REPLACE NONEDITIONABLE FORCE "}

	for range 200 {
		p := prefixes[rng.Intn(len(prefixes))]
		dml := dmls[rng.Intn(len(dmls))]
		// Mutation bypasses must ALWAYS be caught as mutations.
		for _, bad := range []string{
			p + "SELECT 1 FROM dual; " + dml,
			p + "WITH FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f() FROM dual",
			p + "WITH PROCEDURE p IS BEGIN NULL; END; SELECT 1 FROM dual",
			p + "WITH d AS (" + dml + ") SELECT * FROM d",
			p + "EXPLAIN ANALYZE SELECT 1 FROM dual",
			p + "EXPLAIN PLAN INTO my_plan FOR SELECT 1 FROM dual",
			p + "SELECT * FROM emp FOR UPDATE",
			p + "SELECT a INTO v_a FROM emp",
		} {
			if !isMutation(bad) {
				t.Fatalf("bypass missed: %q", bad)
			}
		}
		// Clean reads with mutation text inside strings / Q-quotes must stay Read.
		for _, good := range []string{
			p + "SELECT '" + dml + ";' FROM dual",
			p + "SELECT q'[" + dml + ";]' FROM dual",
			p + "SELECT Q'!" + dml + ";!' FROM dual",
			p + "EXPLAIN PLAN FOR SELECT 1 FROM dual",
		} {
			if isMutation(good) {
				t.Fatalf("false positive on read: %q", good)
			}
		}
		// Trailing semicolon stripped on SQL even before trailing comment; preserved on PL/SQL.
		sqlWithComment := p + "SELECT 1 FROM dual; -- note"
		if got := stripTerminator(sqlWithComment); strings.Contains(got, ";") {
			t.Fatalf("SQL terminator not stripped before comment: %q -> %q", sqlWithComment, got)
		}
		unit := units[rng.Intn(len(units))]
		mod := mods[rng.Intn(len(mods))]
		plsql := fmt.Sprintf("%sCREATE %s%s u1 AS BEGIN NULL; END;", p, mod, unit)
		if !isPLSQLText(plsql) || !strings.HasSuffix(stripTerminator(plsql), ";") {
			t.Fatalf("PL/SQL terminator lost for %q -> %q", plsql, stripTerminator(plsql))
		}
		// Transaction control handles comments and rejects savepoint rollbacks & batches.
		if transactionControl(p+"COMMIT WORK;") != "commit" {
			t.Fatalf("commit not recognized with prefix %q", p)
		}
		if transactionControl(p+"ROLLBACK\tTO\tsp1") != "" || transactionControl(p+"COMMIT; "+dml) != "" {
			t.Fatalf("unsafe transactionControl match with prefix %q", p)
		}
	}
}

func TestPropertyOracleNumberScaleAndNationalCharset(t *testing.T) {
	// Historical bug fc0911e: unspecified scale sentinels (255, 129, -127) must NEVER become NUMBER(38,255).
	for _, sentinel := range []int64{255, 129, -127} {
		for _, prec := range []int64{0, 10, 38} {
			if got := formatWireNumber(prec, sentinel); got != "NUMBER" {
				t.Fatalf("formatWireNumber(%d,%d) = %q, want NUMBER", prec, sentinel, got)
			}
		}
	}
	// Negative Oracle scales encoded as unsigned bytes (172..254 => -84..-2) must decode to signed scales.
	for raw := int64(172); raw <= 254; raw++ {
		want := fmt.Sprintf("NUMBER(10,%d)", int8(raw))
		if got := formatWireNumber(10, raw); got != want {
			t.Fatalf("formatWireNumber(10,%d) = %q, want %q", raw, got, want)
		}
	}
	// Positive scales and integer precisions.
	for p := int64(1); p <= 38; p++ {
		if got := formatWireNumber(p, 0); got != fmt.Sprintf("NUMBER(%d)", p) {
			t.Fatalf("formatWireNumber(%d,0) = %q", p, got)
		}
		if got := formatWireNumber(p, 2); got != fmt.Sprintf("NUMBER(%d,2)", p) {
			t.Fatalf("formatWireNumber(%d,2) = %q", p, got)
		}
	}
	// Historical bug 5d1ddeb: national charset form=2 rewrites only VARCHAR2/CHAR/CLOB.
	for _, tc := range []struct{ in, want2 string }{
		{"VARCHAR2(50)", "NVARCHAR2(50)"}, {"CHAR(10)", "NCHAR(10)"}, {"CLOB", "NCLOB"},
		{"NUMBER(10,2)", "NUMBER(10,2)"}, {"DATE", "DATE"}, {"BLOB", "BLOB"},
	} {
		if got := nationalType(tc.in, 2); got != tc.want2 {
			t.Fatalf("nationalType(%q, 2) = %q, want %q", tc.in, got, tc.want2)
		}
		if got := nationalType(tc.in, 1); got != tc.in {
			t.Fatalf("nationalType(%q, 1) = %q, want %q", tc.in, got, tc.in)
		}
	}
}

func TestPropertyOracleJSONCellEncodingAndNonFinite(t *testing.T) {
	rng := rand.New(rand.NewSource(0xD0C41E702))
	for range 200 {
		// Random []byte BLOB must marshal identically to []int without allocation inflation.
		n := rng.Intn(256)
		blob := make([]byte, n)
		ints := make([]int, n)
		for i := range blob {
			b := byte(rng.Intn(256))
			blob[i], ints[i] = b, int(b)
		}
		gotJSON, err := json.Marshal(cellWithMeta(blob, columnMeta{}))
		if err != nil {
			t.Fatal(err)
		}
		wantJSON, _ := json.Marshal(Value{Type: "bytes", Value: ints})
		if !bytes.Equal(gotJSON, wantJSON) {
			t.Fatalf("blob JSON mismatch:\n got %s\nwant %s", gotJSON, wantJSON)
		}

		// Random text with control chars, HTML chars, quotes, UTF-8 & invalid bytes in QueryResult.
		specials := []string{`"`, `\`, "\n", "\r", "\t", "\b", "\f", "\x00", "\x1f", "<script>&", "中文🚀", "\u2028", "\u2029", "\xff"}
		var sb strings.Builder
		for range 8 {
			sb.WriteString(specials[rng.Intn(len(specials))])
		}
		s := sb.String()
		aff := int64(rng.Intn(100))
		qr := QueryResult{
			QueryID: "q1",
			Columns: []QueryColumn{{Name: "c1", DataType: "VARCHAR2"}},
			Rows: [][]Value{{
				cellWithMeta(s, columnMeta{}),
				cellWithMeta(math.NaN(), columnMeta{}),
				cellWithMeta(math.Inf(1), columnMeta{}),
				cellWithMeta(float32(math.Inf(-1)), columnMeta{}),
				cellWithMeta("123456789012345678", columnMeta{isNumber: true, isSmallInt: true}),
				cellWithMeta("123456789012345678901234567890", columnMeta{isNumber: true, isSmallInt: false}),
				cellWithMeta(nil, columnMeta{}),
			}},
			RowsAffected:  &aff,
			Truncated:     rng.Intn(2) == 0,
			ElapsedMs:     42,
			InTransaction: rng.Intn(2) == 0,
		}
		raw, err := qr.MarshalJSON()
		if err != nil {
			t.Fatalf("QueryResult.MarshalJSON failed: %v", err)
		}
		if strings.Contains(string(raw), `\u003c`) {
			t.Fatalf("HTML chars should not be escaped: %s", raw)
		}
		// Verify wire frame via encodeFrame (SetEscapeHTML(false)) also preserves raw <, >, &.
		wire := encodeFrame(Response{ID: 1, OK: qr})
		if strings.Contains(string(wire), `\u003c`) {
			t.Fatalf("wire frame escaped HTML chars: %s", wire)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("invalid JSON from QueryResult.MarshalJSON: %v\n%s", err, raw)
		}
		rows := decoded["rows"].([]any)
		cells := rows[0].([]any)
		if cells[1].(map[string]any)["value"] != "NaN" || cells[2].(map[string]any)["value"] != "Infinity" || cells[3].(map[string]any)["value"] != "-Infinity" {
			t.Fatalf("non-finite floats encoded wrong: %v", cells[1:4])
		}
		if cells[4].(map[string]any)["type"] != "int" || cells[5].(map[string]any)["type"] != "text" {
			t.Fatalf("NUMBER(18) vs NUMBER(30) precision rule violated: %v", cells[4:6])
		}
	}
}

func TestPropertyOracleSecretRedactionAndConfigValidation(t *testing.T) {
	rng := rand.New(rand.NewSource(0xD0C41E703))
	const alph = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-!#$%^*()"
	for range 200 {
		var b strings.Builder
		b.WriteString("SECR_")
		for range 12 {
			b.WriteByte(alph[rng.Intn(len(alph))])
		}
		pw := b.String()
		rawErr := errors.New("parse \"oracle://admin:" + pw + "@bad host:1521/orcl\": invalid character")
		ce := connectError(rawErr)
		if strings.Contains(ce.Message, pw) {
			t.Fatalf("connectError leaked password %q in %q", pw, ce.Message)
		}
		qe := queryError(rawErr, "q1")
		if strings.Contains(qe.Message, pw) {
			t.Fatalf("queryError leaked password %q in %q", pw, qe.Message)
		}
	}
	pw := "pw"
	base := ConnectionConfig{Kind: "oracle", Host: "db", Port: 1521, ServiceName: "orcl", User: "u"}
	for _, bad := range []ConnectionConfig{
		{Kind: "oracle", Host: "db", Port: 1521, ServiceName: "orcl", User: "u", ConnectBy: "tns"},
		{Kind: "oracle", Host: "db", Port: 1521, ServiceName: "orcl", User: "u", SSLMode: "verify-full"},
		{Kind: "oracle", Host: "db", Port: 70000, ServiceName: "orcl", User: "u"},
	} {
		if _, err := connectURL(bad, &pw); err == nil || err.(*DatabaseError).Code != "invalidConfig" {
			t.Fatalf("expected invalidConfig for %+v, got %v", bad, err)
		}
	}
	if _, err := connectURL(base, &pw); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

type panicDriver struct{ fake }

func (p *panicDriver) ListSchemas(string) ([]SchemaInfo, error) { panic("unexpected driver panic") }

func TestPropertyOracleProtocolErrorSchemaAndResilience(t *testing.T) {
	// Every DatabaseError variant must emit its required fields even when values are empty.
	required := map[string][]string{
		"authenticationFailed": {},
		"mutationNotConfirmed": {},
		"connectionFailed":     {"message"},
		"invalidConfig":        {"message"},
		"internal":             {"message"},
		"query":                {"message"},
		"unknownConnection":    {"connection"},
		"unknownQuery":         {"query"},
		"cancelled":            {"query"},
		"unsupported":          {"kind", "operation"},
	}
	for code, fields := range required {
		raw, err := json.Marshal(&DatabaseError{Code: code})
		if err != nil {
			t.Fatalf("%s marshal failed: %v", code, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s invalid JSON: %v", code, err)
		}
		for _, f := range fields {
			if _, ok := m[f]; !ok {
				t.Fatalf("code=%s missing required field %q in %s", code, f, raw)
			}
		}
	}

	// Serve over pipes with blank lines, bad JSON, and a panicking handler must never crash or hang.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- Serve(&panicDriver{fake{cancelled: make(chan struct{})}}, "9.9.9", inR, outW)
		outW.Close()
	}()
	go func() {
		inW.Write([]byte("\n   \t\nnot-json\n{\"id\":10,\"op\":\"listSchemas\",\"connection\":\"c1\"}\n{\"id\":11,\"op\":\"hello\"}\n"))
		inW.Close()
	}()
	sc := bufio.NewScanner(outR)
	seen := map[uint64]map[string]any{}
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad output line %q: %v", sc.Text(), err)
		}
		seen[uint64(m["id"].(float64))] = m
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if seen[10]["error"] == nil || seen[11]["ok"] == nil {
		t.Fatalf("unexpected responses: %v", seen)
	}
}
