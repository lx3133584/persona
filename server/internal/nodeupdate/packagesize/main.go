// Command packagesize checks the node programs a build has just made against what nodes take (nodeupdate.CheckPackageSize):
// `go run ./internal/nodeupdate/packagesize <file>...`, from server/, on the uncompressed executables. It prints each
// one's size and exits 1 when one is over the budget, so a build that nodes would soon refuse stops there and not when
// someone presses Redeploy.
//
//persona:layer application
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/nwverse/persona/server/internal/nodeupdate"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(files []string, out, errs io.Writer) int {
	if len(files) == 0 {
		fmt.Fprintln(errs, "usage: go run ./internal/nodeupdate/packagesize <node program>...")
		return 2
	}
	code := 0
	for _, file := range files {
		st, err := os.Stat(file)
		if err == nil && !st.Mode().IsRegular() {
			err = fmt.Errorf("%s is not a file", file)
		}
		if err != nil {
			fmt.Fprintln(errs, "packagesize:", err)
			code = 1
			continue
		}
		warning, err := nodeupdate.CheckPackageSize(st.Size())
		fmt.Fprintf(out, "packagesize: %s: %d bytes (%s MB)\n", file, st.Size(), nodeupdate.Megabytes(st.Size()))
		if err != nil {
			fmt.Fprintf(errs, "packagesize: %s: %v\n", file, err)
			code = 1
		} else if warning != "" {
			fmt.Fprintf(errs, "packagesize: warning: %s: %s\n", file, warning)
		}
	}
	return code
}
