// Command afference is the thin binary entrypoint.
package main

import (
	"os"

	"github.com/affer-dev/affer/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:]))
}
