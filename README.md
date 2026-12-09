# docklet-ext-oracle

Oracle driver for [Docklet](../docklet-app), implementing `DatabaseDriver` from
`docklet-driver-api`.

| | |
|---|---|
| Status | Phase 1 skeleton: every operation returns `DatabaseError::Unsupported`; no real connections |
| docklet-driver-api | `0.1` (path dependency until published) |
| Target database versions | Oracle 19c+ (planned) |
| macOS architectures | arm64, x86_64 (pure Rust, no native client yet) |

**Optional extension.** Not part of the default Docklet build. Real connections will need Oracle Instant Client; its installation, Apple Silicon support, dynamic library paths, code signing and redistribution terms must be evaluated before this driver links against it. Users install the client themselves; Docklet does not bundle it.

## Develop

```sh
cargo check
cargo test
```

This crate does not depend on Native Shell or any UI. Passwords arrive as
`docklet_driver_api::Secret` from the app's keychain layer and must never be logged.
