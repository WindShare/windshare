// Command origincheck validates a build-time SuperShare origin with engine/supershare
// so the Rust build script and Go host share one authoritative origin parser.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/windshare/windshare/engine/supershare"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("expected exactly one SuperShare origin argument")
	}
	canonical, err := supershare.ParseOrigin(args[0])
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(stdout, canonical)
	return err
}
