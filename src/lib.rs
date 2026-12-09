//! Oracle driver for Docklet, on rust-oracle (ODPI-C).
//!
//! Oracle Instant Client is loaded at runtime on the first connection, from
//! `DOCKLET_ORACLE_CLIENT_DIR` when set, else from ODPI-C's default search
//! paths. Nothing Oracle-specific is linked into the app at build time.
//!
//! Every method blocks on network I/O inside its future; the host runs them on
//! a background thread.

mod convert;
mod metadata;

use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Instant;

use async_trait::async_trait;
use docklet_driver_api::statement::{StatementKind, classify};
use docklet_driver_api::{
    TableDetails,
    ColumnInfo, ConnectionConfig, ConnectionId, ConnectionSummary, DatabaseDriver, DatabaseError,
    DatabaseKind, ObjectKind, OracleConnectBy, QueryColumn, QueryId, QueryRequest, QueryResult,
    QueryRow, SchemaInfo, Secret, TableDescription, TableInfo,
};
use oracle::Connection;

/// Environment variable naming the Instant Client directory.
pub const CLIENT_DIR_ENV: &str = "DOCKLET_ORACLE_CLIENT_DIR";

/// Upper bound for one fetch round trip, whatever `max_rows` is.
const MAX_FETCH_ARRAY: u32 = 1000;

#[derive(Default)]
pub struct OracleDriver {
    connections: Mutex<HashMap<ConnectionId, Arc<Connection>>>,
    running: Mutex<HashMap<QueryId, ConnectionId>>,
    next_id: AtomicU64,
}

impl std::fmt::Debug for OracleDriver {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("OracleDriver").finish_non_exhaustive()
    }
}

struct Target<'a> {
    connect_string: String,
    user: &'a str,
}

fn target(config: &ConnectionConfig) -> Result<Target<'_>, DatabaseError> {
    let ConnectionConfig::Oracle {
        host,
        port,
        service_name,
        connect_by,
        user,
    } = config
    else {
        return Err(DatabaseError::InvalidConfig {
            message: format!("expected an Oracle config, got {:?}", config.kind()),
        });
    };
    for (field, value) in [
        ("host", host),
        ("service name", service_name),
        ("user", user),
    ] {
        if value.trim().is_empty() {
            return Err(DatabaseError::InvalidConfig {
                message: format!("{field} is required"),
            });
        }
    }
    if *port == 0 {
        return Err(DatabaseError::InvalidConfig {
            message: "port is required".to_owned(),
        });
    }
    let (host, name) = (host.trim(), service_name.trim());
    let connect_string = match connect_by {
        OracleConnectBy::ServiceName => format!("//{host}:{port}/{name}"),
        // Easy Connect has no SID form; a full descriptor does.
        OracleConnectBy::Sid => format!(
            "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST={host})(PORT={port}))(CONNECT_DATA=(SID={name})))"
        ),
    };
    Ok(Target {
        connect_string,
        user,
    })
}

/// Points ODPI-C at Instant Client once, before the first connection.
fn init_client() -> Result<(), DatabaseError> {
    static INIT: OnceLock<Result<(), String>> = OnceLock::new();
    INIT.get_or_init(|| {
        let Some(dir) = std::env::var_os(CLIENT_DIR_ENV) else {
            return Ok(());
        };
        oracle::InitParams::new()
            .oracle_client_lib_dir(dir)
            .and_then(|params| params.init())
            .map(|_| ())
            .map_err(|error| error.to_string())
    })
    .clone()
    .map_err(|message| DatabaseError::ConnectionFailed { message })
}

fn open(config: &ConnectionConfig, secret: Option<&Secret>) -> Result<Connection, DatabaseError> {
    let target = target(config)?;
    let password = secret.ok_or_else(|| DatabaseError::InvalidConfig {
        message: "password is required".to_owned(),
    })?;
    init_client()?;
    let mut connection =
        Connection::connect(target.user, password.expose(), &target.connect_string)
            .map_err(convert::connect_error)?;
    // A database tool commits each statement the user confirmed, as SQL*Plus
    // with AUTOCOMMIT ON does.
    connection.set_autocommit(true);
    Ok(connection)
}

fn server_version(connection: &Connection) -> Option<String> {
    connection.server_version().ok().map(|(version, banner)| {
        let first_line = banner.lines().next().unwrap_or_default().trim().to_owned();
        if first_line.is_empty() {
            version.to_string()
        } else {
            first_line
        }
    })
}

fn query_strings(
    connection: &Connection,
    sql: &str,
    params: &[&dyn oracle::sql_type::ToSql],
) -> Result<Vec<String>, DatabaseError> {
    connection
        .query_as::<String>(sql, params)
        .and_then(|rows| rows.collect::<oracle::Result<Vec<_>>>())
        .map_err(|error| convert::query_error(error, None))
}

/// Oracle rejects a trailing `;` on SQL statements (ORA-00911), but PL/SQL
/// blocks need theirs.
fn strip_terminator(sql: &str) -> &str {
    let trimmed = sql.trim();
    let upper = trimmed.to_ascii_uppercase();
    if upper.starts_with("BEGIN") || upper.starts_with("DECLARE") {
        trimmed
    } else {
        trimmed.trim_end_matches(';').trim_end()
    }
}

impl OracleDriver {
    pub fn new() -> Self {
        Self::default()
    }

    fn connection(&self, id: &ConnectionId) -> Result<Arc<Connection>, DatabaseError> {
        self.connections
            .lock()
            .expect("connection table poisoned")
            .get(id)
            .cloned()
            .ok_or_else(|| DatabaseError::UnknownConnection {
                connection: id.clone(),
            })
    }

    fn run(
        &self,
        connection: &Connection,
        request: &QueryRequest,
    ) -> Result<QueryResult, DatabaseError> {
        let started = Instant::now();
        let fail = |error| convert::query_error(error, Some(&request.query_id));
        let sql = strip_terminator(&request.sql);
        let mut statement = connection
            .statement(sql)
            .fetch_array_size(request.max_rows.saturating_add(1).clamp(1, MAX_FETCH_ARRAY))
            .build()
            .map_err(fail)?;

        if !statement.is_query() {
            statement.execute(&[]).map_err(fail)?;
            let rows_affected = if statement.is_plsql() {
                None
            } else {
                statement.row_count().ok()
            };
            return Ok(QueryResult {
                query_id: request.query_id.clone(),
                columns: Vec::new(),
                rows: Vec::new(),
                rows_affected,
                truncated: false,
                elapsed_ms: started.elapsed().as_millis() as u64,
            });
        }

        let result_set = statement.query(&[]).map_err(fail)?;
        let types: Vec<_> = result_set
            .column_info()
            .iter()
            .map(|c| c.oracle_type().clone())
            .collect();
        let columns = result_set
            .column_info()
            .iter()
            .map(|c| QueryColumn {
                name: c.name().to_owned(),
                data_type: convert::type_name(c.oracle_type()),
            })
            .collect();
        let mut rows = Vec::new();
        let mut truncated = false;
        for row in result_set {
            let row = row.map_err(fail)?;
            if rows.len() as u32 >= request.max_rows {
                truncated = true;
                break;
            }
            let values = row
                .sql_values()
                .iter()
                .zip(&types)
                .map(|(cell, ty)| convert::value(cell, ty))
                .collect::<oracle::Result<Vec<_>>>()
                .map_err(fail)?;
            rows.push(QueryRow(values));
        }
        Ok(QueryResult {
            query_id: request.query_id.clone(),
            columns,
            rows,
            rows_affected: None,
            truncated,
            elapsed_ms: started.elapsed().as_millis() as u64,
        })
    }
}

#[async_trait]
impl DatabaseDriver for OracleDriver {
    fn kind(&self) -> DatabaseKind {
        DatabaseKind::Oracle
    }

    async fn connect(
        &self,
        config: ConnectionConfig,
        secret: Option<Secret>,
    ) -> Result<ConnectionSummary, DatabaseError> {
        let connection = open(&config, secret.as_ref())?;
        let id = ConnectionId(format!(
            "oracle-{}",
            self.next_id.fetch_add(1, Ordering::Relaxed) + 1
        ));
        let summary = ConnectionSummary {
            id: id.clone(),
            kind: DatabaseKind::Oracle,
            server_version: server_version(&connection),
        };
        self.connections
            .lock()
            .expect("connection table poisoned")
            .insert(id, Arc::new(connection));
        Ok(summary)
    }

    async fn test_connection(
        &self,
        config: ConnectionConfig,
        secret: Option<Secret>,
    ) -> Result<ConnectionSummary, DatabaseError> {
        let connection = open(&config, secret.as_ref())?;
        connection.ping().map_err(convert::connect_error)?;
        let summary = ConnectionSummary {
            id: ConnectionId("test".to_owned()),
            kind: DatabaseKind::Oracle,
            server_version: server_version(&connection),
        };
        connection.close().map_err(convert::connect_error)?;
        Ok(summary)
    }

    async fn disconnect(&self, id: &ConnectionId) -> Result<(), DatabaseError> {
        let connection = self
            .connections
            .lock()
            .expect("connection table poisoned")
            .remove(id)
            .ok_or_else(|| DatabaseError::UnknownConnection {
                connection: id.clone(),
            })?;
        connection.close().map_err(convert::connect_error)
    }

    async fn list_schemas(&self, id: &ConnectionId) -> Result<Vec<SchemaInfo>, DatabaseError> {
        let connection = self.connection(id)?;
        // Users created for applications, plus the session's own schema.
        let names = query_strings(
            &connection,
            "SELECT username FROM all_users \
             WHERE oracle_maintained = 'N' OR username = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') \
             ORDER BY username",
            &[],
        )?;
        Ok(names.into_iter().map(|name| SchemaInfo { name }).collect())
    }

    async fn list_tables(
        &self,
        id: &ConnectionId,
        schema: &str,
    ) -> Result<Vec<TableInfo>, DatabaseError> {
        let connection = self.connection(id)?;
        let names = query_strings(
            &connection,
            "SELECT table_name FROM all_tables \
             WHERE owner = :1 AND nested = 'NO' AND secondary = 'N' AND dropped = 'NO' \
             ORDER BY table_name",
            &[&schema],
        )?;
        Ok(names
            .into_iter()
            .map(|name| TableInfo {
                schema: schema.to_owned(),
                name,
                kind: ObjectKind::Table,
            })
            .collect())
    }

    async fn list_views(
        &self,
        id: &ConnectionId,
        schema: &str,
    ) -> Result<Vec<TableInfo>, DatabaseError> {
        let connection = self.connection(id)?;
        let names = query_strings(
            &connection,
            "SELECT view_name FROM all_views WHERE owner = :1 ORDER BY view_name",
            &[&schema],
        )?;
        Ok(names
            .into_iter()
            .map(|name| TableInfo {
                schema: schema.to_owned(),
                name,
                kind: ObjectKind::View,
            })
            .collect())
    }

    async fn describe_table(
        &self,
        id: &ConnectionId,
        schema: &str,
        table: &str,
    ) -> Result<TableDescription, DatabaseError> {
        let connection = self.connection(id)?;
        let fail = |error| convert::query_error(error, None);
        let rows = connection
            .query(
                "SELECT c.column_name, c.data_type, c.char_length, c.data_precision, c.data_scale, \
                        c.nullable, c.data_default, \
                        CASE WHEN pk.column_name IS NULL THEN 0 ELSE 1 END, cm.comments \
                 FROM all_tab_columns c \
                 LEFT JOIN all_col_comments cm ON cm.owner = c.owner \
                     AND cm.table_name = c.table_name AND cm.column_name = c.column_name \
                 LEFT JOIN ( \
                     SELECT cc.owner, cc.table_name, cc.column_name \
                     FROM all_constraints k \
                     JOIN all_cons_columns cc \
                       ON cc.owner = k.owner AND cc.constraint_name = k.constraint_name \
                     WHERE k.constraint_type = 'P' \
                 ) pk ON pk.owner = c.owner AND pk.table_name = c.table_name \
                     AND pk.column_name = c.column_name \
                 WHERE c.owner = :1 AND c.table_name = :2 \
                 ORDER BY c.column_id",
                &[&schema, &table],
            )
            .map_err(fail)?;
        let mut columns = Vec::new();
        for row in rows {
            let row = row.map_err(fail)?;
            let data_type: String = row.get(1).map_err(fail)?;
            columns.push(ColumnInfo {
                name: row.get(0).map_err(fail)?,
                data_type: convert::column_type(
                    &data_type,
                    row.get(2).map_err(fail)?,
                    row.get(3).map_err(fail)?,
                    row.get(4).map_err(fail)?,
                ),
                nullable: row.get::<_, String>(5).map_err(fail)? == "Y",
                default_value: row
                    .get::<_, Option<String>>(6)
                    .map_err(fail)?
                    .map(|value| value.trim().to_owned()),
                primary_key: row.get::<_, i64>(7).map_err(fail)? == 1,
                comment: row
                    .get::<_, Option<String>>(8)
                    .map_err(fail)?
                    .filter(|comment| !comment.trim().is_empty()),
            });
        }
        if columns.is_empty() {
            return Err(DatabaseError::Query {
                message: format!("table or view {schema}.{table} not found"),
                sql_state: None,
            });
        }
        let is_view = !query_strings(
            &connection,
            "SELECT view_name FROM all_views WHERE owner = :1 AND view_name = :2",
            &[&schema, &table],
        )?
        .is_empty();
        Ok(TableDescription {
            table: TableInfo {
                schema: schema.to_owned(),
                name: table.to_owned(),
                kind: if is_view {
                    ObjectKind::View
                } else {
                    ObjectKind::Table
                },
            },
            columns,
        })
    }

    async fn execute_query(
        &self,
        id: &ConnectionId,
        request: QueryRequest,
    ) -> Result<QueryResult, DatabaseError> {
        if classify(&request.sql) == StatementKind::Mutation && !request.allow_mutation {
            return Err(DatabaseError::MutationNotConfirmed);
        }
        let connection = self.connection(id)?;
        self.running
            .lock()
            .expect("query table poisoned")
            .insert(request.query_id.clone(), id.clone());
        let result = self.run(&connection, &request);
        self.running
            .lock()
            .expect("query table poisoned")
            .remove(&request.query_id);
        result
    }

    async fn describe_details(
        &self,
        id: &ConnectionId,
        schema: &str,
        table: &str,
    ) -> Result<TableDetails, DatabaseError> {
        metadata::details(&*self.connection(id)?, schema, table)
    }

    async fn object_ddl(&self, id: &ConnectionId, schema: &str, name: &str) -> Result<String, DatabaseError> {
        metadata::ddl(&*self.connection(id)?, schema, name)
    }

    async fn check(&self) -> Result<String, DatabaseError> {
        init_client()?;
        let version = oracle::Version::client().map_err(|error| DatabaseError::ConnectionFailed {
            message: format!("找不到 Oracle Instant Client：{error}"),
        })?;
        Ok(format!("Oracle Instant Client {version}"))
    }

    async fn cancel_query(&self, id: &ConnectionId, query: &QueryId) -> Result<(), DatabaseError> {
        let running_on = self
            .running
            .lock()
            .expect("query table poisoned")
            .get(query)
            .cloned();
        if running_on.as_ref() != Some(id) {
            return Err(DatabaseError::UnknownQuery {
                query: query.clone(),
            });
        }
        self.connection(id)?
            .break_execution()
            .map_err(|error| convert::query_error(error, None))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn strips_sql_terminators_but_keeps_plsql() {
        assert_eq!(
            strip_terminator("select 1 from dual;  "),
            "select 1 from dual"
        );
        assert_eq!(strip_terminator("begin null; end;"), "begin null; end;");
    }

    #[test]
    fn builds_easy_connect_string() {
        let config = ConnectionConfig::Oracle {
            host: " db ".into(),
            port: 1521,
            service_name: "FREEPDB1".into(),
            connect_by: OracleConnectBy::ServiceName,
            user: "hr".into(),
        };
        assert_eq!(
            target(&config).unwrap().connect_string,
            "//db:1521/FREEPDB1"
        );

        let by_sid = ConnectionConfig::Oracle {
            host: "db".into(),
            port: 1521,
            service_name: "orcl".into(),
            connect_by: OracleConnectBy::Sid,
            user: "hr".into(),
        };
        assert_eq!(
            target(&by_sid).unwrap().connect_string,
            "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db)(PORT=1521))(CONNECT_DATA=(SID=orcl)))"
        );
    }
}
