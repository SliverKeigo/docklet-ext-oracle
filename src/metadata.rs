//! A table's indexes, constraints, foreign keys both ways, triggers, comment
//! and statistics, from the `ALL_*` dictionary views; and its DDL from
//! `DBMS_METADATA`. Only what the user may see: `ALL_*`, never `DBA_*`
//! except for the segment size, which falls back to `USER_SEGMENTS`.

use std::collections::HashMap;

use docklet_driver_api::{
    ConstraintInfo, ConstraintKind, DatabaseError, ForeignKeyTarget, IndexColumn, IndexInfo, ReferencingKey, TableDetails,
    TableStats, TriggerInfo,
};
use oracle::sql_type::ToSql;
use oracle::{Connection, Row};

use crate::convert;

type Result<T> = std::result::Result<T, DatabaseError>;

fn fail(error: oracle::Error) -> DatabaseError {
    convert::query_error(error, None)
}

fn rows(connection: &Connection, sql: &str, params: &[&dyn ToSql]) -> Result<Vec<Row>> {
    connection
        .query(sql, params)
        .and_then(|rows| rows.collect::<oracle::Result<Vec<_>>>())
        .map_err(fail)
}

fn text(row: &Row, index: usize) -> Result<Option<String>> {
    row.get::<_, Option<String>>(index).map_err(fail)
}

fn text_or_empty(row: &Row, index: usize) -> Result<String> {
    Ok(text(row, index)?.unwrap_or_default())
}

const TIME: &str = "'YYYY-MM-DD HH24:MI:SS'";

/// A column name as Oracle writes it in an expression (`"COL"`), bare.
fn unquoted_column(expression: &str) -> Option<&str> {
    let inner = expression.trim().strip_prefix('"')?.strip_suffix('"')?;
    (!inner.contains('"')).then_some(inner)
}

/// The system's NOT NULL checks (`"COL" IS NOT NULL`), which the column list already shows.
fn is_not_null_check(condition: &str) -> bool {
    let condition = condition.trim();
    condition
        .strip_suffix("IS NOT NULL")
        .and_then(|column| unquoted_column(column))
        .is_some()
}

fn indexes(connection: &Connection, schema: &str, table: &str) -> Result<Vec<IndexInfo>> {
    let found = rows(
        connection,
        "SELECT i.index_name, i.uniqueness, i.index_type, i.status, ic.column_name, ic.descend, \
                ie.column_expression, \
                (SELECT MIN(k.constraint_name) FROM all_constraints k \
                  WHERE k.owner = i.table_owner AND k.table_name = i.table_name \
                    AND k.index_name = i.index_name AND k.constraint_type IN ('P', 'U')) \
         FROM all_indexes i \
         JOIN all_ind_columns ic ON ic.index_owner = i.owner AND ic.index_name = i.index_name \
         LEFT JOIN all_ind_expressions ie ON ie.index_owner = ic.index_owner \
              AND ie.index_name = ic.index_name AND ie.column_position = ic.column_position \
         WHERE i.table_owner = :1 AND i.table_name = :2 \
         ORDER BY i.index_name, ic.column_position",
        &[&schema, &table],
    )?;
    let mut out: Vec<IndexInfo> = Vec::new();
    for row in found {
        let name = text_or_empty(&row, 0)?;
        let column = text_or_empty(&row, 4)?;
        let descending = text(&row, 5)?.as_deref() == Some("DESC");
        // A descending or function-based key is an expression; a descending
        // plain column is its quoted name.
        let key = match text(&row, 6)? {
            Some(expression) => match unquoted_column(&expression) {
                Some(column) => IndexColumn { name: column.to_owned(), descending, expression: false },
                None => IndexColumn { name: expression.trim().to_owned(), descending, expression: true },
            },
            None => IndexColumn { name: column, descending, expression: false },
        };
        match out.last_mut().filter(|index| index.name == name) {
            Some(index) => index.columns.push(key),
            None => out.push(IndexInfo {
                name,
                columns: vec![key],
                unique: text(&row, 1)?.as_deref() == Some("UNIQUE"),
                index_type: text_or_empty(&row, 2)?,
                status: text_or_empty(&row, 3)?,
                constraint: text(&row, 7)?,
            }),
        }
    }
    Ok(out)
}

/// The columns of every constraint of a table, in key order.
fn constraint_columns(connection: &Connection, schema: &str, table: &str) -> Result<HashMap<String, Vec<String>>> {
    let mut columns: HashMap<String, Vec<String>> = HashMap::new();
    for row in rows(
        connection,
        "SELECT constraint_name, column_name FROM all_cons_columns \
         WHERE owner = :1 AND table_name = :2 ORDER BY constraint_name, position",
        &[&schema, &table],
    )? {
        columns.entry(text_or_empty(&row, 0)?).or_default().push(text_or_empty(&row, 1)?);
    }
    Ok(columns)
}

fn key_columns(connection: &Connection, owner: &str, constraint: &str) -> Result<Vec<String>> {
    rows(
        connection,
        "SELECT column_name FROM all_cons_columns WHERE owner = :1 AND constraint_name = :2 ORDER BY position",
        &[&owner, &constraint],
    )?
    .iter()
    .map(|row| text_or_empty(row, 0))
    .collect()
}

fn constraints(connection: &Connection, schema: &str, table: &str) -> Result<Vec<ConstraintInfo>> {
    let columns = constraint_columns(connection, schema, table)?;
    let mut out = Vec::new();
    for row in rows(
        connection,
        "SELECT k.constraint_name, k.constraint_type, k.status, k.validated, k.generated, \
                k.r_owner, r.table_name, k.r_constraint_name, k.delete_rule, k.search_condition \
         FROM all_constraints k \
         LEFT JOIN all_constraints r ON r.owner = k.r_owner AND r.constraint_name = k.r_constraint_name \
         WHERE k.owner = :1 AND k.table_name = :2 AND k.constraint_type IN ('P', 'U', 'C', 'R') \
         ORDER BY DECODE(k.constraint_type, 'P', 1, 'U', 2, 'R', 3, 4), k.constraint_name",
        &[&schema, &table],
    )? {
        let name = text_or_empty(&row, 0)?;
        let kind = match text_or_empty(&row, 1)?.as_str() {
            "P" => ConstraintKind::PrimaryKey,
            "U" => ConstraintKind::Unique,
            "R" => ConstraintKind::ForeignKey,
            _ => ConstraintKind::Check,
        };
        let generated_name = text(&row, 4)?.as_deref() == Some("GENERATED NAME");
        let condition = text(&row, 9)?;
        if kind == ConstraintKind::Check && generated_name && condition.as_deref().is_some_and(is_not_null_check) {
            continue;
        }
        let references = match (kind, text(&row, 5)?, text(&row, 6)?, text(&row, 7)?) {
            (ConstraintKind::ForeignKey, Some(owner), Some(target), Some(key)) => Some(ForeignKeyTarget {
                columns: key_columns(connection, &owner, &key)?,
                schema: owner,
                table: target,
                on_delete: text(&row, 8)?.unwrap_or_else(|| "NO ACTION".into()),
            }),
            _ => None,
        };
        out.push(ConstraintInfo {
            columns: columns.get(&name).cloned().unwrap_or_default(),
            name,
            kind,
            enabled: text(&row, 2)?.as_deref() == Some("ENABLED"),
            validated: text(&row, 3)?.as_deref() == Some("VALIDATED"),
            generated_name,
            condition: if kind == ConstraintKind::Check { condition.map(|c| c.trim().to_owned()) } else { None },
            references,
        });
    }
    Ok(out)
}

fn referenced_by(connection: &Connection, schema: &str, table: &str) -> Result<Vec<ReferencingKey>> {
    let mut out = Vec::new();
    for row in rows(
        connection,
        "SELECT c.constraint_name, c.owner, c.table_name, p.constraint_name, c.delete_rule, c.status \
         FROM all_constraints c \
         JOIN all_constraints p ON p.owner = c.r_owner AND p.constraint_name = c.r_constraint_name \
         WHERE p.owner = :1 AND p.table_name = :2 AND c.constraint_type = 'R' \
         ORDER BY c.owner, c.table_name, c.constraint_name",
        &[&schema, &table],
    )? {
        let (name, owner) = (text_or_empty(&row, 0)?, text_or_empty(&row, 1)?);
        out.push(ReferencingKey {
            columns: key_columns(connection, &owner, &name)?,
            referenced_columns: key_columns(connection, schema, &text_or_empty(&row, 3)?)?,
            name,
            schema: owner,
            table: text_or_empty(&row, 2)?,
            on_delete: text(&row, 4)?.unwrap_or_else(|| "NO ACTION".into()),
            enabled: text(&row, 5)?.as_deref() == Some("ENABLED"),
        });
    }
    Ok(out)
}

fn triggers(connection: &Connection, schema: &str, table: &str) -> Result<Vec<TriggerInfo>> {
    let mut out = Vec::new();
    for row in rows(
        connection,
        "SELECT trigger_name, trigger_type, triggering_event, status, description, when_clause, trigger_body \
         FROM all_triggers WHERE table_owner = :1 AND table_name = :2 ORDER BY trigger_name",
        &[&schema, &table],
    )? {
        let when = text(&row, 5)?.filter(|w| !w.trim().is_empty());
        let source = format!(
            "CREATE OR REPLACE TRIGGER {}\n{}{}",
            text_or_empty(&row, 4)?.trim_end(),
            when.map(|w| format!("WHEN ({})\n", w.trim())).unwrap_or_default(),
            text_or_empty(&row, 6)?.trim_end(),
        );
        out.push(TriggerInfo {
            name: text_or_empty(&row, 0)?,
            timing: text_or_empty(&row, 1)?,
            event: text_or_empty(&row, 2)?,
            enabled: text(&row, 3)?.as_deref() == Some("ENABLED"),
            source,
        });
    }
    Ok(out)
}

fn stats(connection: &Connection, schema: &str, table: &str) -> Result<TableStats> {
    let mut stats = TableStats::default();
    let sql = format!(
        "SELECT num_rows, tablespace_name, partitioned, temporary, TO_CHAR(last_analyzed, {TIME}) \
         FROM all_tables WHERE owner = :1 AND table_name = :2"
    );
    if let Some(row) = rows(connection, &sql, &[&schema, &table])?.first() {
        stats.num_rows = row.get(0).map_err(fail)?;
        stats.tablespace = text(row, 1)?;
        stats.partitioned = text(row, 2)?.as_deref() == Some("YES");
        stats.temporary = text(row, 3)?.as_deref() == Some("Y");
        stats.last_analyzed = text(row, 4)?;
    }
    let sql = format!(
        "SELECT TO_CHAR(created, {TIME}), TO_CHAR(last_ddl_time, {TIME}) FROM all_objects \
         WHERE owner = :1 AND object_name = :2 AND object_type IN ('TABLE', 'VIEW')"
    );
    if let Some(row) = rows(connection, &sql, &[&schema, &table])?.first() {
        stats.created = text(row, 0)?;
        stats.last_ddl = text(row, 1)?;
    }
    // DBA_SEGMENTS needs a privilege; the user's own tables are in USER_SEGMENTS.
    let size = |sql: &str| {
        rows(connection, sql, &[&schema, &table])
            .ok()
            .and_then(|found| found.first().and_then(|row| row.get::<_, Option<i64>>(0).ok().flatten()))
    };
    stats.size_bytes = size("SELECT SUM(bytes) FROM dba_segments WHERE owner = :1 AND segment_name = :2")
        .or_else(|| size("SELECT SUM(bytes) FROM user_segments WHERE USER = :1 AND segment_name = :2"));
    Ok(stats)
}

pub fn details(connection: &Connection, schema: &str, table: &str) -> Result<TableDetails> {
    let first = |sql: &str| -> Result<Option<String>> {
        Ok(match rows(connection, sql, &[&schema, &table])?.first() {
            Some(row) => text(row, 0)?,
            None => None,
        })
    };
    Ok(TableDetails {
        comment: first("SELECT comments FROM all_tab_comments WHERE owner = :1 AND table_name = :2")?
            .filter(|c| !c.trim().is_empty()),
        indexes: indexes(connection, schema, table)?,
        constraints: constraints(connection, schema, table)?,
        referenced_by: referenced_by(connection, schema, table)?,
        triggers: triggers(connection, schema, table)?,
        stats: stats(connection, schema, table)?,
        view_query: first("SELECT text FROM all_views WHERE owner = :1 AND view_name = :2")?,
    })
}

/// ORA-31608: the object has no dependent objects of the asked type.
fn none_of_that(error: &DatabaseError) -> bool {
    matches!(error, DatabaseError::Query { message, .. } if message.contains("ORA-31608"))
}

fn metadata(connection: &Connection, sql: &str, params: &[&dyn ToSql]) -> Result<Option<String>> {
    match connection.query_row_as::<String>(sql, params).map_err(fail) {
        Ok(ddl) => Ok(Some(ddl.trim().to_owned())),
        Err(error) if none_of_that(&error) => Ok(None),
        Err(error) => Err(error),
    }
}

/// The table's or view's DDL: the object, then its other indexes, comments and triggers.
pub fn ddl(connection: &Connection, schema: &str, name: &str) -> Result<String> {
    connection
        .execute(
            "BEGIN \
               DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'SQLTERMINATOR', TRUE); \
               DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'PRETTY', TRUE); \
               DBMS_METADATA.SET_TRANSFORM_PARAM(DBMS_METADATA.SESSION_TRANSFORM, 'SEGMENT_ATTRIBUTES', FALSE); \
             END;",
            &[],
        )
        .map_err(fail)?;
    let kind = rows(
        connection,
        "SELECT object_type FROM all_objects WHERE owner = :1 AND object_name = :2 AND object_type IN ('TABLE', 'VIEW')",
        &[&schema, &name],
    )?
    .first()
    .map(|row| text_or_empty(row, 0))
    .transpose()?
    .ok_or_else(|| DatabaseError::Query { message: format!("{schema}.{name} 不存在或没有权限"), sql_state: None })?;

    let mut parts = Vec::new();
    parts.extend(metadata(connection, "SELECT DBMS_METADATA.GET_DDL(:1, :2, :3) FROM dual", &[&kind, &name, &schema])?);
    if kind == "TABLE" {
        // Indexes a key constraint makes come with the table's DDL already.
        for index in indexes(connection, schema, name)?.into_iter().filter(|i| i.constraint.is_none()) {
            let owner = rows(connection, "SELECT owner FROM all_indexes WHERE index_name = :1 AND table_owner = :2", &[&index.name, &schema])?
                .first()
                .map(|row| text_or_empty(row, 0))
                .transpose()?
                .unwrap_or_else(|| schema.to_owned());
            parts.extend(metadata(connection, "SELECT DBMS_METADATA.GET_DDL('INDEX', :1, :2) FROM dual", &[&index.name, &owner])?);
        }
    }
    for dependent in ["COMMENT", "TRIGGER"] {
        parts.extend(metadata(
            connection,
            "SELECT DBMS_METADATA.GET_DEPENDENT_DDL(:1, :2, :3) FROM dual",
            &[&dependent, &name, &schema],
        )?);
    }
    Ok(parts.join("\n\n"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn recognizes_the_systems_not_null_checks() {
        assert!(is_not_null_check("\"NAME\" IS NOT NULL"));
        assert!(!is_not_null_check("STATUS IN ('A', 'B')"));
        assert!(!is_not_null_check("\"A\" IS NOT NULL AND \"B\" > 0"));
        assert_eq!(unquoted_column("\"CREATED_AT\""), Some("CREATED_AT"));
        assert_eq!(unquoted_column("UPPER(\"NAME\")"), None);
    }
}
