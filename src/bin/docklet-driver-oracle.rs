//! The Oracle driver as Docklet starts it: requests on stdin, replies on stdout.
//! Instant Client's directory comes in `DOCKLET_ORACLE_CLIENT_DIR` (the
//! driver's setting in Docklet).

use std::sync::Arc;

fn main() -> std::io::Result<()> {
    docklet_driver_api::protocol::serve(Arc::new(docklet_ext_oracle::OracleDriver::new()), env!("CARGO_PKG_VERSION"))
}
