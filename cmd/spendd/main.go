// Command spendd attributes AI spend from OpenTelemetry GenAI telemetry.
package main

import (
	"os"
	"runtime/debug"

	"github.com/alexremn/spendd/internal/cli"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	info, ok := debug.ReadBuildInfo()
	os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, buildVersion(version, info, ok)))
}

// buildVersion prefers the ldflags version and falls back to the module version that
// "go install …@vX" records, so such a binary does not report "dev".
func buildVersion(ldflags string, info *debug.BuildInfo, ok bool) string {
	if ldflags != "dev" || !ok {
		return ldflags
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	return ldflags
}
