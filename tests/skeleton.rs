use docklet_driver_api::{
    ConnectionConfig, ConnectionId, DatabaseDriver, DatabaseError, DatabaseKind, OracleConnectBy,
    QueryId, QueryRequest, Secret,
};
use docklet_ext_oracle::OracleDriver;
use futures_executor::block_on;

fn config() -> ConnectionConfig {
    ConnectionConfig::Oracle {
        host: "localhost".into(),
        port: 1521,
        service_name: "FREEPDB1".into(),
        connect_by: OracleConnectBy::ServiceName,
        user: "dev".into(),
    }
}

#[test]
fn reports_its_kind_and_is_object_safe() {
    let driver: Box<dyn DatabaseDriver> = Box::new(OracleDriver::new());
    assert_eq!(driver.kind(), DatabaseKind::Oracle);
}

#[test]
fn rejects_config_of_another_kind() {
    let other = ConnectionConfig::Sqlite {
        path: "/tmp/x.db".into(),
        read_only: true,
    };
    assert!(matches!(
        block_on(OracleDriver::new().connect(other, None)),
        Err(DatabaseError::InvalidConfig { .. })
    ));
}

#[test]
fn rejects_missing_fields_and_password_before_touching_the_network() {
    let driver = OracleDriver::new();
    let blank = ConnectionConfig::Oracle {
        host: "".into(),
        port: 1521,
        service_name: "X".into(),
        connect_by: OracleConnectBy::ServiceName,
        user: "u".into(),
    };
    assert_eq!(
        block_on(driver.connect(blank, Some(Secret::new("p")))),
        Err(DatabaseError::InvalidConfig {
            message: "host is required".into()
        })
    );
    assert_eq!(
        block_on(driver.test_connection(config(), None)),
        Err(DatabaseError::InvalidConfig {
            message: "password is required".into()
        })
    );
}

#[test]
fn unknown_connection_is_an_error() {
    let driver = OracleDriver::new();
    let id = ConnectionId("missing".into());
    assert_eq!(
        block_on(driver.list_schemas(&id)),
        Err(DatabaseError::UnknownConnection {
            connection: id.clone()
        })
    );
    assert_eq!(
        block_on(driver.cancel_query(&id, &QueryId("q".into()))),
        Err(DatabaseError::UnknownQuery {
            query: QueryId("q".into())
        })
    );
}

#[test]
fn mutations_need_confirmation() {
    let request = QueryRequest {
        query_id: QueryId("q".into()),
        sql: "delete from employees".into(),
        max_rows: 10,
        allow_mutation: false,
    };
    assert_eq!(
        block_on(OracleDriver::new().execute_query(&ConnectionId("any".into()), request)),
        Err(DatabaseError::MutationNotConfirmed)
    );
}

/// Against a real database. Needs Instant Client and these variables:
/// `DOCKLET_ORACLE_TEST_HOST`, `_PORT`, `_SERVICE`, `_USER`, `_PASSWORD`
/// (and `DOCKLET_ORACLE_CLIENT_DIR` unless the client is on the default path).
/// Run with `cargo test -- --ignored`.
#[test]
#[ignore = "needs an Oracle database and Instant Client"]
fn round_trip_against_a_real_database() {
    let env = |name: &str| {
        std::env::var(format!("DOCKLET_ORACLE_TEST_{name}"))
            .unwrap_or_else(|_| panic!("DOCKLET_ORACLE_TEST_{name} is not set"))
    };
    let config = ConnectionConfig::Oracle {
        host: env("HOST"),
        port: env("PORT").parse().expect("port"),
        service_name: env("SERVICE"),
        connect_by: if std::env::var("DOCKLET_ORACLE_TEST_SID").is_ok() {
            OracleConnectBy::Sid
        } else {
            OracleConnectBy::ServiceName
        },
        user: env("USER"),
    };
    let secret = Secret::new(env("PASSWORD"));
    let driver = OracleDriver::new();

    let tested = block_on(driver.test_connection(config.clone(), Some(secret.clone()))).unwrap();
    assert!(tested.server_version.is_some());

    let summary = block_on(driver.connect(config, Some(secret))).unwrap();
    let id = summary.id;
    let user = env("USER").to_uppercase();

    let allow = |sql: &str| QueryRequest {
        query_id: QueryId("setup".into()),
        sql: sql.into(),
        max_rows: 10,
        allow_mutation: true,
    };
    let _ = block_on(driver.execute_query(&id, allow("drop table docklet_probe purge")));
    block_on(driver.execute_query(
        &id,
        allow(
            "create table docklet_probe (id number(6) primary key, name varchar2(20) not null, \
             price number(8,2), note clob)",
        ),
    ))
    .unwrap();
    let inserted = block_on(driver.execute_query(
        &id,
        allow("insert into docklet_probe select level, 'n' || level, level / 4, null from dual connect by level <= 5"),
    ))
    .unwrap();
    assert_eq!(inserted.rows_affected, Some(5));

    assert!(
        block_on(driver.list_schemas(&id))
            .unwrap()
            .iter()
            .any(|s| s.name == user)
    );
    assert!(
        block_on(driver.list_tables(&id, &user))
            .unwrap()
            .iter()
            .any(|t| t.name == "DOCKLET_PROBE")
    );

    let description = block_on(driver.describe_table(&id, &user, "DOCKLET_PROBE")).unwrap();
    let types: Vec<_> = description
        .columns
        .iter()
        .map(|c| c.data_type.as_str())
        .collect();
    assert_eq!(types, ["NUMBER(6)", "VARCHAR2(20)", "NUMBER(8,2)", "CLOB"]);
    assert!(description.columns[0].primary_key && !description.columns[0].nullable);

    let result = block_on(driver.execute_query(
        &id,
        QueryRequest {
            query_id: QueryId("read".into()),
            sql: "select id, name, price, note from docklet_probe order by id;".into(),
            max_rows: 3,
            allow_mutation: false,
        },
    ))
    .unwrap();
    assert_eq!(result.columns.len(), 4);
    assert_eq!(result.rows.len(), 3);
    assert!(result.truncated);
    assert_eq!(result.rows[0].0[0], docklet_driver_api::Value::Int(1));
    assert_eq!(result.rows[0].0[3], docklet_driver_api::Value::Null);

    block_on(driver.execute_query(&id, allow("drop table docklet_probe purge"))).unwrap();
    block_on(driver.disconnect(&id)).unwrap();
}

/// Read-only check against an existing database: creates nothing, changes
/// nothing. Same variables as `round_trip_against_a_real_database`.
#[test]
#[ignore = "needs an Oracle database and Instant Client"]
fn read_only_against_a_real_database() {
    let env = |name: &str| {
        std::env::var(format!("DOCKLET_ORACLE_TEST_{name}"))
            .unwrap_or_else(|_| panic!("DOCKLET_ORACLE_TEST_{name} is not set"))
    };
    let config = ConnectionConfig::Oracle {
        host: env("HOST"),
        port: env("PORT").parse().expect("port"),
        service_name: env("SERVICE"),
        connect_by: if std::env::var("DOCKLET_ORACLE_TEST_SID").is_ok() {
            OracleConnectBy::Sid
        } else {
            OracleConnectBy::ServiceName
        },
        user: env("USER"),
    };
    let secret = Secret::new(env("PASSWORD"));
    let driver = OracleDriver::new();

    let tested = block_on(driver.test_connection(config.clone(), Some(secret.clone()))).unwrap();
    println!("server: {:?}", tested.server_version);

    let id = block_on(driver.connect(config, Some(secret))).unwrap().id;
    let user = env("USER").to_uppercase();

    let schemas = block_on(driver.list_schemas(&id)).unwrap();
    println!("schemas: {}", schemas.len());
    assert!(schemas.iter().any(|s| s.name == user), "own schema listed");

    let tables = block_on(driver.list_tables(&id, &user)).unwrap();
    let views = block_on(driver.list_views(&id, &user)).unwrap();
    println!("{user}: {} tables, {} views", tables.len(), views.len());

    if let Some(table) = tables.first() {
        let description = block_on(driver.describe_table(&id, &user, &table.name)).unwrap();
        println!(
            "{}: {:?}",
            table.name,
            description
                .columns
                .iter()
                .take(6)
                .map(|c| format!(
                    "{} {}{}",
                    c.name,
                    c.data_type,
                    if c.primary_key { " PK" } else { "" }
                ))
                .collect::<Vec<_>>()
        );
        assert!(!description.columns.is_empty());

        // What the app's data tab sends: a page, then the count of the rows.
        let page = block_on(driver.execute_query(
            &id,
            QueryRequest {
                query_id: QueryId("page".into()),
                sql: format!(
                    "SELECT *\nFROM {user}.{}\nORDER BY 1 DESC\nOFFSET 0 ROWS FETCH NEXT 50 ROWS ONLY",
                    table.name
                ),
                max_rows: 50,
                allow_mutation: false,
            },
        ))
        .unwrap();
        let count = block_on(driver.execute_query(
            &id,
            QueryRequest {
                query_id: QueryId("count".into()),
                sql: format!("SELECT COUNT(*)\nFROM {user}.{}", table.name),
                max_rows: 1,
                allow_mutation: false,
            },
        ))
        .unwrap();
        println!(
            "{}: page of {} rows, count {:?}",
            table.name,
            page.rows.len(),
            count.rows[0].0[0]
        );
        assert!(page.rows.len() <= 50);
        assert_eq!(page.columns.len(), description.columns.len());
    }

    let result = block_on(
        driver.execute_query(
            &id,
            QueryRequest {
                query_id: QueryId("read".into()),
                sql: "select level as n, 'row ' || level as label, sysdate as at, null as nothing \
                  from dual connect by level <= 5;"
                    .into(),
                max_rows: 3,
                allow_mutation: false,
            },
        ),
    )
    .unwrap();
    println!("columns: {:?}", result.columns);
    println!("first row: {:?}", result.rows[0]);
    assert_eq!(result.rows.len(), 3);
    assert!(result.truncated);
    assert_eq!(
        result.rows[0].0[1],
        docklet_driver_api::Value::Text("row 1".into())
    );
    assert_eq!(result.rows[0].0[3], docklet_driver_api::Value::Null);

    assert_eq!(
        block_on(driver.execute_query(
            &id,
            QueryRequest {
                query_id: QueryId("blocked".into()),
                sql: "delete from dual".into(),
                max_rows: 1,
                allow_mutation: false,
            },
        )),
        Err(DatabaseError::MutationNotConfirmed)
    );

    block_on(driver.disconnect(&id)).unwrap();
}
