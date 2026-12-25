// Command gen writes the list of the commits this checkout is made from into lineage/dist, which personad and
// persona-node embed: `go generate ./internal/runtimepkg` runs it with the runtime packages, so every way of building
// them has it.
//
//persona:layer application
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/nwverse/persona/server/internal/update/lineage"
)

func main() {
	repo := flag.String("repo", ".", "a directory of the checkout")
	out := flag.String("out", filepath.Join("..", "update", "lineage", "dist"), "where the list goes (its README.md stays)")
	flag.Parse()
	count, why, err := lineage.Generate(*repo, *out)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lineage gen:", err)
		os.Exit(1)
	}
	if why != nil {
		fmt.Printf("lineage: no list of commits (%v): updating a computer to this build asks first\n", why)
		return
	}
	fmt.Printf("lineage: %d commits\n", count)
}
