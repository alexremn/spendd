// Command spendd attributes AI spend from OpenTelemetry GenAI telemetry.
package main

import (
	"os"

	"github.com/alexremn/spendd/internal/cli"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, version))
}
