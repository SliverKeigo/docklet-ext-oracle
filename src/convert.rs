//! Maps Oracle types, values and errors onto `docklet-driver-api`'s DTOs.

use docklet_driver_api::{DatabaseError, QueryId, Value};
use oracle::SqlValue;
use oracle::sql_type::OracleType;

/// ORA-01017: invalid username/password.
const ORA_INVALID_CREDENTIALS: i32 = 1017;
/// ORA-01013: user requested cancel of current operation (`break_execution`).
const ORA_USER_CANCEL: i32 = 1013;

fn ora_code(error: &oracle::Error) -> Option<i32> {
    error.db_error().map(|db| db.code())
}

pub fn connect_error(error: oracle::Error) -> DatabaseError {
    if ora_code(&error) == Some(ORA_INVALID_CREDENTIALS) {
        return DatabaseError::AuthenticationFailed;
    }
    let message = error.to_string();
    if message.contains("DPI-1047") {
        // ODPI-C could not load libclntsh: Instant Client is missing.
        return DatabaseError::ConnectionFailed {
            message: format!(
                "Oracle Instant Client not found. Install Instant Client for macOS and set \
                 DOCKLET_ORACLE_CLIENT_DIR to its directory. ({message})"
            ),
        };
    }
    DatabaseError::ConnectionFailed { message }
}

pub fn query_error(error: oracle::Error, query: Option<&QueryId>) -> DatabaseError {
    match (ora_code(&error), query) {
        (Some(ORA_USER_CANCEL), Some(query)) => DatabaseError::Cancelled {
            query: query.clone(),
        },
        (code, _) => DatabaseError::Query {
            message: error.to_string(),
            sql_state: code.map(|code| format!("ORA-{code:05}")),
        },
    }
}

/// The column type as Oracle spells it in DDL (`VARCHAR2(20)`, `NUMBER(8,2)`).
pub fn type_name(ty: &OracleType) -> String {
    ty.to_string()
}

/// Formats an `ALL_TAB_COLUMNS` row's type like Oracle's DDL.
pub fn column_type(
    data_type: &str,
    char_length: Option<u32>,
    precision: Option<u32>,
    scale: Option<i32>,
) -> String {
    match data_type {
        "VARCHAR2" | "NVARCHAR2" | "CHAR" | "NCHAR" | "RAW" | "VARCHAR" => match char_length {
            Some(length) if length > 0 => format!("{data_type}({length})"),
            _ => data_type.to_owned(),
        },
        "NUMBER" => match (precision, scale) {
            (Some(p), Some(s)) if s != 0 => format!("NUMBER({p},{s})"),
            (Some(p), _) => format!("NUMBER({p})"),
            (None, Some(0)) => "INTEGER".to_owned(),
            _ => "NUMBER".to_owned(),
        },
        other => other.to_owned(),
    }
}

/// Converts one fetched cell. Integers that fit `i64` become `Int`; other
/// numbers, dates and text keep Oracle's text form so no precision is lost.
pub fn value(cell: &SqlValue, ty: &OracleType) -> oracle::Result<Value> {
    if cell.is_null()? {
        return Ok(Value::Null);
    }
    Ok(match ty {
        OracleType::Number(precision, 0) if (1..=18).contains(precision) => Value::Int(cell.get()?),
        OracleType::Int64 => Value::Int(cell.get()?),
        OracleType::BinaryFloat | OracleType::BinaryDouble => Value::Float(cell.get()?),
        OracleType::Boolean => Value::Bool(cell.get()?),
        OracleType::Raw(_) | OracleType::LongRaw | OracleType::BLOB => Value::Bytes(cell.get()?),
        _ => Value::Text(cell.get()?),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn formats_column_types_like_ddl() {
        assert_eq!(
            column_type("VARCHAR2", Some(20), None, None),
            "VARCHAR2(20)"
        );
        assert_eq!(column_type("NUMBER", None, Some(8), Some(2)), "NUMBER(8,2)");
        assert_eq!(column_type("NUMBER", None, Some(6), Some(0)), "NUMBER(6)");
        assert_eq!(column_type("NUMBER", None, None, Some(0)), "INTEGER");
        assert_eq!(column_type("NUMBER", None, None, None), "NUMBER");
        assert_eq!(column_type("DATE", Some(0), None, None), "DATE");
    }
}
