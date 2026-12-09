# docklet-ext-oracle

Oracle driver for [Docklet](https://github.com/SliverKeigo): a process Docklet
starts and talks to over stdin/stdout, in the JSON-lines protocol of
[docklet-driver-api](https://github.com/SliverKeigo/docklet-driver-api)
(`protocol.rs`; mirrored in `protocol.go`).

Built on [go-ora](https://github.com/sijms/go-ora), Oracle's network protocol
in pure Go: **no Oracle Instant Client**, one executable, Oracle Database 10.2
to 23ai.

## Develop

```sh
go test ./...                 # unit and protocol tests
./scripts/package.sh          # dist/oracle, installable from Docklet's settings
```

Read-only check against a real database (creates and changes nothing):

```sh
DOCKLET_ORACLE_TEST_HOST=... DOCKLET_ORACLE_TEST_PORT=1521 \
DOCKLET_ORACLE_TEST_SID=orcl   # or DOCKLET_ORACLE_TEST_SERVICE=...
DOCKLET_ORACLE_TEST_USER=... DOCKLET_ORACLE_TEST_PASSWORD=... \
go test -run RealDatabase -v
```

## Release

Set `version` in `manifest.json` and `DriverVersion` in `main.go`, then push
the tag `v<version>`. The workflow builds darwin-arm64 and darwin-x64, and
publishes them with `driver.json`, which Docklet reads to download the driver.
