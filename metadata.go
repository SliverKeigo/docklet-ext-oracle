// A table's indexes, constraints, foreign keys both ways, triggers, comment
// and statistics, from the ALL_* dictionary views; and its DDL from
// DBMS_METADATA. Only what the user may see: ALL_*, never DBA_* except for
// the segment size, which falls back to USER_SEGMENTS.
package main

import (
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

// unquotedColumn: a column name as Oracle writes it in an expression (`"COL"`), bare.
func unquotedColumn(expression string) (string, bool) {
	inner, ok := strings.CutPrefix(strings.TrimSpace(expression), `"`)
	if !ok {
		return "", false
	}
	inner, ok = strings.CutSuffix(inner, `"`)
	if !ok || strings.Contains(inner, `"`) {
		return "", false
	}
	return inner, true
}

// isNotNullCheck: the system's NOT NULL checks, which the column list already shows.
func isNotNullCheck(condition string) bool {
	column, ok := strings.CutSuffix(strings.TrimSpace(condition), "IS NOT NULL")
	if !ok {
		return false
	}
	_, ok = unquotedColumn(column)
	return ok
}

func indexes(s *session, schema, table string) ([]IndexInfo, error) {
	rows, err := s.text(`
		SELECT i.index_name, i.uniqueness, i.index_type, i.status, ic.column_name, ic.descend,
		       ie.column_expression,
		       (SELECT MIN(k.constraint_name) FROM all_constraints k
		         WHERE k.owner = i.table_owner AND k.table_name = i.table_name
		           AND k.index_name = i.index_name AND k.constraint_type IN ('P', 'U'))
		FROM all_indexes i
		JOIN all_ind_columns ic ON ic.index_owner = i.owner AND ic.index_name = i.index_name
		LEFT JOIN all_ind_expressions ie ON ie.index_owner = ic.index_owner
		     AND ie.index_name = ic.index_name AND ie.column_position = ic.column_position
		WHERE i.table_owner = :1 AND i.table_name = :2
		ORDER BY i.index_name, ic.column_position`, schema, table)
	if err != nil {
		return nil, err
	}
	out := []IndexInfo{}
	for _, row := range rows {
		name := row[0].String
		descending := row[5].String == "DESC"
		// A descending or function-based key is an expression; a descending
		// plain column is its quoted name.
		key := IndexColumn{Name: row[4].String, Descending: descending}
		if row[6].Valid {
			if column, ok := unquotedColumn(row[6].String); ok {
				key.Name = column
			} else {
				key = IndexColumn{Name: strings.TrimSpace(row[6].String), Descending: descending, Expression: true}
			}
		}
		if n := len(out); n > 0 && out[n-1].Name == name {
			out[n-1].Columns = append(out[n-1].Columns, key)
			continue
		}
		out = append(out, IndexInfo{
			Name:       name,
			Columns:    []IndexColumn{key},
			Unique:     row[1].String == "UNIQUE",
			IndexType:  row[2].String,
			Status:     row[3].String,
			Constraint: opt(row[7]),
		})
	}
	return out, nil
}

func keyColumns(s *session, owner, constraint string) ([]string, error) {
	return s.strings("SELECT column_name FROM all_cons_columns WHERE owner = :1 AND constraint_name = :2 ORDER BY position", owner, constraint)
}

func constraints(s *session, schema, table string) ([]ConstraintInfo, error) {
	columnRows, err := s.text(`SELECT constraint_name, column_name FROM all_cons_columns
		WHERE owner = :1 AND table_name = :2 ORDER BY constraint_name, position`, schema, table)
	if err != nil {
		return nil, err
	}
	columns := map[string][]string{}
	for _, row := range columnRows {
		columns[row[0].String] = append(columns[row[0].String], row[1].String)
	}
	rows, err := s.text(`
		SELECT k.constraint_name, k.constraint_type, k.status, k.validated, k.generated,
		       k.r_owner, r.table_name, k.r_constraint_name, k.delete_rule, k.search_condition
		FROM all_constraints k
		LEFT JOIN all_constraints r ON r.owner = k.r_owner AND r.constraint_name = k.r_constraint_name
		WHERE k.owner = :1 AND k.table_name = :2 AND k.constraint_type IN ('P', 'U', 'C', 'R')
		ORDER BY DECODE(k.constraint_type, 'P', 1, 'U', 2, 'R', 3, 4), k.constraint_name`, schema, table)
	if err != nil {
		return nil, err
	}
	out := []ConstraintInfo{}
	for _, row := range rows {
		kind := map[string]string{"P": "primaryKey", "U": "unique", "R": "foreignKey"}[row[1].String]
		if kind == "" {
			kind = "check"
		}
		generated := row[4].String == "GENERATED NAME"
		if kind == "check" && generated && row[9].Valid && isNotNullCheck(row[9].String) {
			continue
		}
		info := ConstraintInfo{
			Name:          row[0].String,
			Kind:          kind,
			Columns:       columns[row[0].String],
			Enabled:       row[2].String == "ENABLED",
			Validated:     row[3].String == "VALIDATED",
			GeneratedName: generated,
		}
		if info.Columns == nil {
			info.Columns = []string{}
		}
		if kind == "check" && row[9].Valid {
			condition := strings.TrimSpace(row[9].String)
			info.Condition = &condition
		}
		if kind == "foreignKey" && row[5].Valid && row[6].Valid && row[7].Valid {
			target, err := keyColumns(s, row[5].String, row[7].String)
			if err != nil {
				return nil, err
			}
			onDelete := "NO ACTION"
			if row[8].Valid {
				onDelete = row[8].String
			}
			info.References = &ForeignKeyTarget{Schema: row[5].String, Table: row[6].String, Columns: target, OnDelete: onDelete}
		}
		out = append(out, info)
	}
	return out, nil
}

func referencedBy(s *session, schema, table string) ([]ReferencingKey, error) {
	rows, err := s.text(`
		SELECT c.constraint_name, c.owner, c.table_name, p.constraint_name, c.delete_rule, c.status
		FROM all_constraints c
		JOIN all_constraints p ON p.owner = c.r_owner AND p.constraint_name = c.r_constraint_name
		WHERE p.owner = :1 AND p.table_name = :2 AND c.constraint_type = 'R'
		ORDER BY c.owner, c.table_name, c.constraint_name`, schema, table)
	if err != nil {
		return nil, err
	}
	out := []ReferencingKey{}
	for _, row := range rows {
		columns, err := keyColumns(s, row[1].String, row[0].String)
		if err != nil {
			return nil, err
		}
		referenced, err := keyColumns(s, schema, row[3].String)
		if err != nil {
			return nil, err
		}
		onDelete := "NO ACTION"
		if row[4].Valid {
			onDelete = row[4].String
		}
		out = append(out, ReferencingKey{
			Name: row[0].String, Schema: row[1].String, Table: row[2].String,
			Columns: columns, ReferencedColumns: referenced, OnDelete: onDelete, Enabled: row[5].String == "ENABLED",
		})
	}
	return out, nil
}

func triggers(s *session, schema, table string) ([]TriggerInfo, error) {
	rows, err := s.text(`SELECT trigger_name, trigger_type, triggering_event, status, description, when_clause, trigger_body
		FROM all_triggers WHERE table_owner = :1 AND table_name = :2 ORDER BY trigger_name`, schema, table)
	if err != nil {
		return nil, err
	}
	out := []TriggerInfo{}
	for _, row := range rows {
		when := ""
		if strings.TrimSpace(row[5].String) != "" {
			when = fmt.Sprintf("WHEN (%s)\n", strings.TrimSpace(row[5].String))
		}
		out = append(out, TriggerInfo{
			Name: row[0].String, Timing: row[1].String, Event: row[2].String, Enabled: row[3].String == "ENABLED",
			Source: fmt.Sprintf("CREATE OR REPLACE TRIGGER %s\n%s%s", strings.TrimRight(row[4].String, " \t\r\n"), when, strings.TrimRight(row[6].String, " \t\r\n")),
		})
	}
	return out, nil
}

func stats(s *session, schema, table string) (TableStats, error) {
	var out TableStats
	rows, err := s.text(`SELECT num_rows, tablespace_name, partitioned, temporary, TO_CHAR(last_analyzed, `+timeFormat+`)
		FROM all_tables WHERE owner = :1 AND table_name = :2`, schema, table)
	if err != nil {
		return out, err
	}
	if len(rows) > 0 {
		row := rows[0]
		out.NumRows, out.Tablespace = optInt(row[0]), opt(row[1])
		out.Partitioned, out.Temporary = row[2].String == "YES", row[3].String == "Y"
		out.LastAnalyzed = opt(row[4])
	}
	rows, err = s.text(`SELECT TO_CHAR(created, `+timeFormat+`), TO_CHAR(last_ddl_time, `+timeFormat+`) FROM all_objects
		WHERE owner = :1 AND object_name = :2 AND object_type IN ('TABLE', 'VIEW')`, schema, table)
	if err != nil {
		return out, err
	}
	if len(rows) > 0 {
		out.Created, out.LastDDL = opt(rows[0][0]), opt(rows[0][1])
	}
	// Prefer USER_SEGMENTS for the session's own schema (avoids ORA-00942 and
	// DBA_SEGMENTS overhead); fall back to DBA_SEGMENTS for other schemas once.
	if strings.EqualFold(schema, s.user) {
		if found, err := s.text("SELECT SUM(bytes) FROM user_segments WHERE segment_name = :1", table); err == nil && len(found) > 0 {
			if size := optInt(found[0][0]); size != nil {
				out.SizeBytes = size
				return out, nil
			}
		}
	}
	s.mu.Lock()
	skipDba := s.noDbaSegments
	s.mu.Unlock()
	if !skipDba {
		found, err := s.text("SELECT SUM(bytes) FROM dba_segments WHERE owner = :1 AND segment_name = :2", schema, table)
		if err == nil && len(found) > 0 {
			if size := optInt(found[0][0]); size != nil {
				out.SizeBytes = size
			}
		} else if e, ok := err.(*DatabaseError); ok && e.SQLState != nil && *e.SQLState == "ORA-00942" {
			s.mu.Lock()
			s.noDbaSegments = true
			s.mu.Unlock()
		}
	}
	return out, nil
}

func details(s *session, schema, table string) (TableDetails, error) {
	first := func(query string) (*string, error) {
		rows, err := s.text(query, schema, table)
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		return opt(rows[0][0]), nil
	}
	var d TableDetails
	var err error
	if d.Comment, err = first("SELECT comments FROM all_tab_comments WHERE owner = :1 AND table_name = :2"); err != nil {
		return d, err
	}
	if d.Comment != nil && strings.TrimSpace(*d.Comment) == "" {
		d.Comment = nil
	}
	if d.Indexes, err = indexes(s, schema, table); err != nil {
		return d, err
	}
	if d.Constraints, err = constraints(s, schema, table); err != nil {
		return d, err
	}
	if d.ReferencedBy, err = referencedBy(s, schema, table); err != nil {
		return d, err
	}
	if d.Triggers, err = triggers(s, schema, table); err != nil {
		return d, err
	}
	if d.Stats, err = stats(s, schema, table); err != nil {
		return d, err
	}
	d.ViewQuery, err = first("SELECT text FROM all_views WHERE owner = :1 AND view_name = :2")
	return d, err
}

// metadataDDL: one DBMS_METADATA answer; nothing when ORA-31608 says the
// object has no dependents of that type.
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

// objectDDL: the table's or view's DDL, then its other indexes, comments and triggers.
func objectDDL(s *session, schema, name string) (string, error) {
	if _, err := s.on().ExecContext(bg(), `BEGIN
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'SQLTERMINATOR', TRUE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'PRETTY', TRUE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'SEGMENT_ATTRIBUTES', FALSE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'REF_CONSTRAINTS', TRUE);
	END;`); err != nil {
		return "", queryError(err, "")
	}
	kinds, err := s.strings(`SELECT object_type FROM all_objects
		WHERE owner = :1 AND object_name = :2 AND object_type IN ('TABLE', 'VIEW')`, schema, name)
	if err != nil {
		return "", err
	}
	if len(kinds) == 0 {
		return "", &DatabaseError{Code: "query", Message: fmt.Sprintf("%s.%s 不存在或没有权限", schema, name)}
	}
	kind := kinds[0]
	var parts []string
	add := func(ddl string, err error) error {
		if err == nil && ddl != "" {
			parts = append(parts, ddl)
		}
		return err
	}
	if err := add(metadataDDL(s, "SELECT DBMS_METADATA.GET_DDL(:1, :2, :3) FROM dual", kind, name, schema)); err != nil {
		return "", err
	}
	if kind == "TABLE" {
		found, err := indexes(s, schema, name)
		if err != nil {
			return "", err
		}
		for _, index := range found {
			// Indexes a key constraint makes come with the table's DDL already.
			if index.Constraint != nil {
				continue
			}
			owner := schema
			if owners, err := s.strings("SELECT owner FROM all_indexes WHERE index_name = :1 AND table_owner = :2", index.Name, schema); err == nil && len(owners) > 0 {
				owner = owners[0]
			}
			if err := add(metadataDDL(s, "SELECT DBMS_METADATA.GET_DDL('INDEX', :1, :2) FROM dual", index.Name, owner)); err != nil {
				return "", err
			}
		}
	}
	for _, dependent := range []string{"COMMENT", "TRIGGER"} {
		if err := add(metadataDDL(s, "SELECT DBMS_METADATA.GET_DEPENDENT_DDL(:1, :2, :3) FROM dual", dependent, name, schema)); err != nil {
			return "", err
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// listObjects: every object of `schema` an export script can write, with each
// table's same-schema foreign-key targets so data loads in dependency order.
func listObjects(s *session, schema string) ([]SchemaObject, error) {
	tableRows, err := s.strings(`SELECT table_name FROM all_tables
		WHERE owner = :1 AND nested = 'NO' AND secondary = 'N' AND dropped = 'NO'
		ORDER BY table_name`, schema)
	if err != nil {
		return nil, err
	}
	refRows, err := s.text(`
		SELECT DISTINCT k.table_name, r.table_name
		FROM all_constraints k
		JOIN all_constraints r ON r.owner = k.r_owner AND r.constraint_name = k.r_constraint_name
		WHERE k.owner = :1 AND k.constraint_type = 'R' AND r.owner = :2`, schema, schema)
	if err != nil {
		return nil, err
	}
	refs := map[string][]string{}
	for _, row := range refRows {
		refs[row[0].String] = append(refs[row[0].String], row[1].String)
	}
	out := make([]SchemaObject, 0, len(tableRows))
	for _, name := range tableRows {
		r := refs[name]
		if r == nil {
			r = []string{}
		}
		out = append(out, SchemaObject{Kind: "TABLE", Name: name, References: r})
	}
	otherRows, err := s.text(`
		SELECT object_type, object_name
		FROM all_objects
		WHERE owner = :1
		  AND object_type IN ('TYPE', 'SEQUENCE', 'VIEW', 'FUNCTION', 'PROCEDURE', 'PACKAGE', 'TRIGGER')
		  AND object_name NOT LIKE 'BIN$%'
		ORDER BY object_type, object_name`, schema)
	if err != nil {
		return nil, err
	}
	for _, row := range otherRows {
		out = append(out, SchemaObject{Kind: row[0].String, Name: row[1].String, References: []string{}})
	}
	return out, nil
}

// exportDDL: one object's DDL for an export script, with a table's foreign
// keys separated so rows can load before constraints are added.
func exportDDL(s *session, schema, kind, name string) (ExportedDdl, error) {
	refParam := "TRUE"
	if kind == "TABLE" {
		refParam = "FALSE"
	}
	if _, err := s.on().ExecContext(bg(), `BEGIN
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'SQLTERMINATOR', TRUE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'PRETTY', TRUE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'SEGMENT_ATTRIBUTES', FALSE);
		DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'REF_CONSTRAINTS', `+refParam+`);
	END;`); err != nil {
		return ExportedDdl{}, queryError(err, "")
	}
	var parts []string
	add := func(ddl string, err error) error {
		if err == nil && ddl != "" {
			parts = append(parts, ddl)
		}
		return err
	}
	if err := add(metadataDDL(s, "SELECT DBMS_METADATA.GET_DDL(:1, :2, :3) FROM dual", kind, name, schema)); err != nil {
		return ExportedDdl{}, err
	}
	var foreignKeys string
	if kind == "TABLE" {
		found, err := indexes(s, schema, name)
		if err != nil {
			return ExportedDdl{}, err
		}
		for _, index := range found {
			if index.Constraint != nil {
				continue
			}
			owner := schema
			if owners, err := s.strings("SELECT owner FROM all_indexes WHERE index_name = :1 AND table_owner = :2", index.Name, schema); err == nil && len(owners) > 0 {
				owner = owners[0]
			}
			if err := add(metadataDDL(s, "SELECT DBMS_METADATA.GET_DDL('INDEX', :1, :2) FROM dual", index.Name, owner)); err != nil {
				return ExportedDdl{}, err
			}
		}
		if err := add(metadataDDL(s, "SELECT DBMS_METADATA.GET_DEPENDENT_DDL('COMMENT', :1, :2) FROM dual", name, schema)); err != nil {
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
