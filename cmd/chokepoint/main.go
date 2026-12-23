// Command chokepoint drives concurrent HTTP, database and Redis load and reports
// which layer is the bottleneck.
package main

import (
	"os"

	"github.com/bograh/chokepoint/internal/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr))
}
