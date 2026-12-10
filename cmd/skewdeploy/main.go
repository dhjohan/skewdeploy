// Command skewdeploy is the stateless CLI entrypoint. Milestone M0A exposes
// only the read-only Tier 0 diff gate.
package main

import (
	"context"
	"os"

	"github.com/dhjohan/skewdeploy/internal/cli"
)

func main() {
	os.Exit(cli.Main(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
