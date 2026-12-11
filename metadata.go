// Dictionary metadata (ALL_*) and DBMS_METADATA DDL export for Oracle.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

const timeFormat = "'YYYY-MM-DD HH24:MI:SS'"

func opt(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func optInt(v sql.NullString) *int64 {
	if !v.Valid {
		return nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v.String), 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func unquotedColumn(expr string) (string, bool) {
	inner, ok := strings.CutPrefix(strings.TrimSpace(expr), `"`)
	if !ok {
		return "", false
	}
	inner, ok = strings.CutSuffix(inner, `"`)
	return inner, ok && !strings.Contains(inner, `"`)
}

func isNotNullCheck(cond string) bool {
	col, ok := strings.CutSuffix(strings.TrimSpace(cond), "IS NOT NULL")
	_, ok2 := unquotedColumn(col)
	return ok && ok2
}

func indexes(s *session, schema, table string) ([]IndexInfo, map[string]string, error) {
	rows, err := s.text(`
		SELECT i.index_name, i.uniqueness, i.index_type, i.status, ic.column_name, ic.descend, ie.column_expression,
		       (SELECT MIN(k.constraint_name) FROM all_constraints k
		         WHERE k.owner = i.table_owner AND k.table_name = i.table_name AND k.index_owner = i.owner
		           AND k.index_name = i.index_name AND k.constraint_type IN ('P', 'U')), i.owner
		FROM all_indexes i
		JOIN all_ind_columns ic ON ic.index_owner = i.owner AND ic.index_name = i.index_name
		LEFT JOIN all_ind_expressions ie ON ie.index_owner = ic.index_owner AND ie.index_name = ic.index_name AND ie.column_position = ic.column_position
		WHERE i.table_owner = :1 AND i.table_name = :2 ORDER BY i.index_name, ic.column_position`, schema, table)
	if err != nil {
		return nil, nil, err
	}
	out, owners := []IndexInfo{}, map[string]string{}
	for _, row := range rows {
		name, desc := row[0].String, row[5].String == "DESC"
		key := IndexColumn{Name: row[4].String, Descending: desc}
		if row[6].Valid {
			if col, ok := unquotedColumn(row[6].String); ok {
				key.Name = col
			} else {
				key = IndexColumn{Name: strings.TrimSpace(row[6].String), Descending: desc, Expression: true}
			}
		}
		if n := len(out); n > 0 && out[n-1].Name == name {
			out[n-1].Columns = append(out[n-1].Columns, key)
			continue
		}
		owners[name] = row[8].String
		out = append(out, IndexInfo{Name: name, Columns: []IndexColumn{key}, Unique: row[1].String == "UNIQUE", IndexType: row[2].String, Status: row[3].String, Constraint: opt(row[7])})
	}
	return out, owners, nil
}

func constraints(s *session, schema, table string) ([]ConstraintInfo, error) {
	colRows, err := s.text(`SELECT constraint_name, column_name FROM all_cons_columns WHERE owner = :1 AND table_name = :2 ORDER BY constraint_name, position`, schema, table)
	if err != nil {
		return nil, err
	}
	cols := map[string][]string{}
	for _, r := range colRows {
		cols[r[0].String] = append(cols[r[0].String], r[1].String)
	}
	rows, err := s.text(`
		SELECT k.constraint_name, k.constraint_type, k.status, k.validated, k.generated,
		       k.r_owner, r.table_name, k.r_constraint_name, k.delete_rule, k.search_condition
		FROM all_constraints k LEFT JOIN all_constraints r ON r.owner = k.r_owner AND r.constraint_name = k.r_constraint_name
		WHERE k.owner = :1 AND k.table_name = :2 AND k.constraint_type IN ('P', 'U', 'C', 'R')
		ORDER BY DECODE(k.constraint_type, 'P', 1, 'U', 2, 'R', 3, 4), k.constraint_name`, schema, table)
	if err != nil {
		return nil, err
	}
	type refKey struct{ owner, name string }
	refCols := map[refKey][]string{}
	for _, r := range rows {
		if r[1].String == "R" && r[5].Valid && r[7].Valid {
			refRows, err := s.text(`
				SELECT cc.owner, cc.constraint_name, cc.column_name FROM all_cons_columns cc
				JOIN (SELECT DISTINCT r_owner, r_constraint_name FROM all_constraints WHERE owner = :1 AND table_name = :2 AND constraint_type = 'R' AND r_owner IS NOT NULL) fk
				  ON cc.owner = fk.r_owner AND cc.constraint_name = fk.r_constraint_name
				ORDER BY cc.owner, cc.constraint_name, cc.position`, schema, table)
			if err != nil {
				return nil, err
			}
			for _, rr := range refRows {
				k := refKey{rr[0].String, rr[1].String}
				refCols[k] = append(refCols[k], rr[2].String)
			}
			break
		}
	}
	out := []ConstraintInfo{}
	for _, r := range rows {
		kind := "check"
		switch r[1].String {
		case "P":
			kind = "primaryKey"
		case "U":
			kind = "unique"
		case "R":
			kind = "foreignKey"
		}
		gen := r[4].String == "GENERATED NAME"
		if kind == "check" && gen && r[9].Valid && isNotNullCheck(r[9].String) {
			continue
		}
		c := cols[r[0].String]
		if c == nil {
			c = []string{}
		}
		info := ConstraintInfo{Name: r[0].String, Kind: kind, Columns: c, Enabled: r[2].String == "ENABLED", Validated: r[3].String == "VALIDATED", GeneratedName: gen}
		if kind == "check" && r[9].Valid {
			cond := strings.TrimSpace(r[9].String)
			info.Condition = &cond
		}
		if kind == "foreignKey" && r[5].Valid && r[6].Valid && r[7].Valid {
			target := refCols[refKey{r[5].String, r[7].String}]
			if target == nil {
				target = []string{}
			}
			onDel := "NO ACTION"
			if r[8].Valid {
				onDel = r[8].String
			}
			info.References = &ForeignKeyTarget{Schema: r[5].String, Table: r[6].String, Columns: target, OnDelete: onDel}
		}
		out = append(out, info)
	}
	return out, nil
}

// referencedBy loads incoming foreign keys and their column pairs in 1 single query.
func referencedBy(s *session, schema, table string) ([]ReferencingKey, error) {
	rows, err := s.text(`
		SELECT c.constraint_name, c.owner, c.table_name, c.delete_rule, c.status, cc.column_name, pc.column_name
		FROM all_constraints c
		JOIN all_constraints p ON p.owner = c.r_owner AND p.constraint_name = c.r_constraint_name
		JOIN all_cons_columns cc ON cc.owner = c.owner AND cc.constraint_name = c.constraint_name
		JOIN all_cons_columns pc ON pc.owner = p.owner AND pc.constraint_name = p.constraint_name AND pc.position = cc.position
		WHERE p.owner = :1 AND p.table_name = :2 AND c.constraint_type = 'R'
		ORDER BY c.owner, c.table_name, c.constraint_name, cc.position`, schema, table)
	if err != nil {
		return nil, err
	}
	out := []ReferencingKey{}
	for _, r := range rows {
		if n := len(out); n > 0 && out[n-1].Name == r[0].String && out[n-1].Schema == r[1].String && out[n-1].Table == r[2].String {
			out[n-1].Columns = append(out[n-1].Columns, r[5].String)
			out[n-1].ReferencedColumns = append(out[n-1].ReferencedColumns, r[6].String)
			continue
		}
		onDel := "NO ACTION"
		if r[3].Valid {
			onDel = r[3].String
		}
		out = append(out, ReferencingKey{Name: r[0].String, Schema: r[1].String, Table: r[2].String, Columns: []string{r[5].String}, ReferencedColumns: []string{r[6].String}, OnDelete: onDel, Enabled: r[4].String == "ENABLED"})
	}
	return out, nil
}

func triggers(s *session, schema, table string) ([]TriggerInfo, error) {
	rows, err := s.text(`SELECT trigger_name, trigger_type, triggering_event, status, description, when_clause, trigger_body FROM all_triggers WHERE table_owner = :1 AND table_name = :2 ORDER BY trigger_name`, schema, table)
	if err != nil {
		return nil, err
	}
	out := make([]TriggerInfo, 0, len(rows))
	for _, r := range rows {
		when := ""
		if w := strings.TrimSpace(r[5].String); w != "" {
			when = "WHEN (" + w + ")\n"
		}
		out = append(out, TriggerInfo{
			Name: r[0].String, Timing: r[1].String, Event: r[2].String, Enabled: r[3].String == "ENABLED",
			Source: fmt.Sprintf("CREATE OR REPLACE TRIGGER %s\n%s%s", strings.TrimRight(r[4].String, " \t\r\n"), when, strings.TrimRight(r[6].String, " \t\r\n")),
		})
	}
	return out, nil
}

func stats(s *session, schema, table string, isView bool) (TableStats, error) {
	var out TableStats
	if !isView {
		rows, err := s.text(`SELECT num_rows, tablespace_name, partitioned, temporary, TO_CHAR(last_analyzed, `+timeFormat+`) FROM all_tables WHERE owner = :1 AND table_name = :2`, schema, table)
		if err != nil {
			return out, err
		}
		if len(rows) > 0 {
			r := rows[0]
			out.NumRows, out.Tablespace, out.Partitioned, out.Temporary, out.LastAnalyzed = optInt(r[0]), opt(r[1]), r[2].String == "YES", r[3].String == "Y", opt(r[4])
		}
	}
	rows, err := s.text(`SELECT TO_CHAR(created, `+timeFormat+`), TO_CHAR(last_ddl_time, `+timeFormat+`) FROM all_objects WHERE owner = :1 AND object_name = :2 AND object_type IN ('TABLE', 'VIEW')`, schema, table)
	if err != nil {
		return out, err
	}
	if len(rows) > 0 {
		out.Created, out.LastDDL = opt(rows[0][0]), opt(rows[0][1])
	}
	if isView {
		return out, nil
	}
	if strings.EqualFold(schema, s.user) {
		if found, err := s.text("SELECT SUM(bytes) FROM user_segments WHERE segment_name = :1", table); err == nil && len(found) > 0 {
			if size := optInt(found[0][0]); size != nil {
				out.SizeBytes = size
				return out, nil
			}
		}
	}
	s.mu.Lock()
	skip := s.noDbaSegments
	s.mu.Unlock()
	if !skip {
		if found, err := s.text("SELECT SUM(bytes) FROM dba_segments WHERE owner = :1 AND segment_name = :2", schema, table); err == nil && len(found) > 0 {
			out.SizeBytes = optInt(found[0][0])
		} else if e, ok := err.(*DatabaseError); ok && e.SQLState != nil && *e.SQLState == "ORA-00942" {
			s.mu.Lock()
			s.noDbaSegments = true
			s.mu.Unlock()
		}
	}
	return out, nil
}

func details(s *session, schema, table string) (TableDetails, error) {
	first := func(q string) (*string, error) {
		rows, err := s.text(q, schema, table)
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		return opt(rows[0][0]), nil
	}
	d := TableDetails{Indexes: []IndexInfo{}, Constraints: []ConstraintInfo{}, ReferencedBy: []ReferencingKey{}, Triggers: []TriggerInfo{}}
	var err error
	if d.Comment, err = first("SELECT comments FROM all_tab_comments WHERE owner = :1 AND table_name = :2"); err != nil {
		return d, err
	}
	if d.Comment != nil && strings.TrimSpace(*d.Comment) == "" {
		d.Comment = nil
	}
	if d.ViewQuery, err = first("SELECT text FROM all_views WHERE owner = :1 AND view_name = :2"); err != nil {
		return d, err
	}
	isView := d.ViewQuery != nil
	if !isView {
		if d.Indexes, _, err = indexes(s, schema, table); err != nil {
			return d, err
		}
		if d.Constraints, err = constraints(s, schema, table); err != nil {
			return d, err
		}
		if d.ReferencedBy, err = referencedBy(s, schema, table); err != nil {
			return d, err
		}
	}
	if d.Triggers, err = triggers(s, schema, table); err != nil {
		return d, err
	}
	d.Stats, err = stats(s, schema, table, isView)
	return d, err
}

func metadataDDL(s *session, query string, args ...any) (string, error) {
	rows, err := s.text(query, args...)
	if err != nil {
		if strings.Contains(err.Error(), "ORA-31608") {
			return "", nil
		}
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return strings.TrimSpace(rows[0][0].String), nil
}

func ensureDDLTransform(s *session, refConstraints bool) error {
	mode, refParam := "ref_false", "FALSE"
	if refConstraints {
		mode, refParam = "ref_true", "TRUE"
	}
	if s.ddlTransform == mode {
		return nil
	}
	if _, err := s.on().ExecContext(context.Background(), `BEGIN
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'SQLTERMINATOR', TRUE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'PRETTY', TRUE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'SEGMENT_ATTRIBUTES', FALSE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'REF_CONSTRAINTS', `+refParam+`);
	END;`); err != nil {
		return queryError(err, "")
	}
	s.ddlTransform = mode
	return nil
}

func appendDDL(s *session, parts *[]string, query string, args ...any) error {
	ddl, err := metadataDDL(s, query, args...)
	if err == nil && ddl != "" {
		*parts = append(*parts, ddl)
	}
	return err
}

func appendTableIndexes(s *session, schema, name string, parts *[]string) error {
	found, owners, err := indexes(s, schema, name)
	if err != nil {
		return err
	}
	for _, idx := range found {
		if idx.Constraint != nil {
			continue
		}
		owner := owners[idx.Name]
		if owner == "" {
			owner = schema
		}
		if err := appendDDL(s, parts, "SELECT DBMS_METADATA.GET_DDL('INDEX', :1, :2) FROM dual", idx.Name, owner); err != nil {
			return err
		}
	}
	return nil
}

func objectDDL(s *session, schema, name string) (string, error) {
	if err := ensureDDLTransform(s, true); err != nil {
		return "", err
	}
	kinds, err := s.strings(`SELECT object_type FROM all_objects WHERE owner = :1 AND object_name = :2 AND object_type IN ('TABLE', 'VIEW')`, schema, name)
	if err != nil {
		return "", err
	}
	if len(kinds) == 0 {
		return "", &DatabaseError{Code: "query", Message: fmt.Sprintf("%s.%s 不存在或没有权限", schema, name)}
	}
	var parts []string
	if err := appendDDL(s, &parts, "SELECT DBMS_METADATA.GET_DDL(:1, :2, :3) FROM dual", kinds[0], name, schema); err != nil {
		return "", err
	}
	if kinds[0] == "TABLE" {
		if err := appendTableIndexes(s, schema, name, &parts); err != nil {
			return "", err
		}
	}
	for _, dep := range []string{"COMMENT", "TRIGGER"} {
		if err := appendDDL(s, &parts, "SELECT DBMS_METADATA.GET_DEPENDENT_DDL(:1, :2, :3) FROM dual", dep, name, schema); err != nil {
			return "", err
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func listObjects(s *session, schema string) ([]SchemaObject, error) {
	tables, err := s.strings(`SELECT table_name FROM all_tables WHERE owner = :1 AND nested = 'NO' AND secondary = 'N' AND dropped = 'NO' ORDER BY table_name`, schema)
	if err != nil {
		return nil, err
	}
	refRows, err := s.text(`SELECT DISTINCT k.table_name, r.table_name FROM all_constraints k JOIN all_constraints r ON r.owner = k.r_owner AND r.constraint_name = k.r_constraint_name WHERE k.owner = :1 AND k.constraint_type = 'R' AND r.owner = :2`, schema, schema)
	if err != nil {
		return nil, err
	}
	refs := map[string][]string{}
	for _, r := range refRows {
		refs[r[0].String] = append(refs[r[0].String], r[1].String)
	}
	out := make([]SchemaObject, 0, len(tables))
	for _, name := range tables {
		r := refs[name]
		if r == nil {
			r = []string{}
		}
		out = append(out, SchemaObject{Kind: "TABLE", Name: name, References: r})
	}
	others, err := s.text(`SELECT object_type, object_name FROM all_objects WHERE owner = :1 AND object_type IN ('TYPE', 'SEQUENCE', 'VIEW', 'FUNCTION', 'PROCEDURE', 'PACKAGE', 'TRIGGER') AND object_name NOT LIKE 'BIN$%' ORDER BY object_type, object_name`, schema)
	if err != nil {
		return nil, err
	}
	for _, r := range others {
		out = append(out, SchemaObject{Kind: r[0].String, Name: r[1].String, References: []string{}})
	}
	return out, nil
}

func exportDDL(s *session, schema, kind, name string) (ExportedDdl, error) {
	if err := ensureDDLTransform(s, kind != "TABLE"); err != nil {
		return ExportedDdl{}, err
	}
	var parts []string
	if err := appendDDL(s, &parts, "SELECT DBMS_METADATA.GET_DDL(:1, :2, :3) FROM dual", kind, name, schema); err != nil {
		return ExportedDdl{}, err
	}
	var foreignKeys string
	if kind == "TABLE" {
		if err := appendTableIndexes(s, schema, name, &parts); err != nil {
			return ExportedDdl{}, err
		}
		if err := appendDDL(s, &parts, "SELECT DBMS_METADATA.GET_DEPENDENT_DDL('COMMENT', :1, :2) FROM dual", name, schema); err != nil {
			return ExportedDdl{}, err
		}
		fk, err := metadataDDL(s, "SELECT DBMS_METADATA.GET_DEPENDENT_DDL('REF_CONSTRAINT', :1, :2) FROM dual", name, schema)
		if err != nil {
			return ExportedDdl{}, err
		}
		foreignKeys = fk
	}
	return ExportedDdl{DDL: strings.Join(parts, "\n\n"), ForeignKeys: foreignKeys}, nil
}
