// Command gentables writes conditions/ready-reasons-tables.json from the Go tables.
// It is run by go generate in the conditions package, so it writes into the working directory.
package main

import (
	"fmt"
	"os"

	"github.com/krateo-platformops/plumbing/conditions"
)

func main() {
	b, err := conditions.TablesJSON()
	if err != nil {
		fmt.Fprintln(os.Stderr, "gentables:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(conditions.TablesFile, b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "gentables:", err)
		os.Exit(1)
	}
}
