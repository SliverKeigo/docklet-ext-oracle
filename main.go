// docklet-driver-oracle: Docklet's Oracle driver, a process Docklet starts and
// talks to on stdin and stdout (protocol.go). Needs no Oracle client.
package main

import (
	"context"
	"fmt"
	"os"
)

// DriverVersion must match manifest.json's version (a test checks).
const DriverVersion = "0.1.3"

func bg() context.Context { return context.Background() }

func main() {
	if err := Serve(NewOracleDriver(), DriverVersion, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
