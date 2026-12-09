// Package command provides the shared identity, exit-code contract, output
// stream primitives, and interleaved flag-parsing used by wind subcommands.
package command

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Name stays independent of os.Args[0] so help and diagnostics remain stable
// when callers invoke the executable through an absolute path or a symlink.
const Name = "wind"

// ExitCode defines the process exit status contract shared across all wind
// commands so scripts can distinguish retryable network errors, user input
// errors, and source drift.
type ExitCode int

const (
	ExitOK      ExitCode = 0
	ExitFailure ExitCode = 1 // Runtime failure: interrupted transfer, local IO, cleanup/inspection failure, internal error.
	ExitUsage   ExitCode = 2 // User error: arguments, capability/key, selection, manifest limit.
	ExitNetwork ExitCode = 3 // Network or relay unreachable or denied.
	ExitDrift   ExitCode = 4 // Source modified during share.
)

// Int returns the OS process exit code.
func (code ExitCode) Int() int {
	return int(code)
}

// LineOutput commits complete diagnostic records immediately; it is not a byte stream.
type LineOutput interface {
	WriteLines(...string)
}

// WriteLines writes records to output when non-nil.
func WriteLines(output LineOutput, records ...string) {
	if output != nil {
		output.WriteLines(records...)
	}
}

// WriteLinef formats one diagnostic record and writes it to output when non-nil.
func WriteLinef(output LineOutput, format string, args ...any) {
	if output != nil {
		output.WriteLines(fmt.Sprintf(format, args...))
	}
}

// ErrOutputUnavailable reports that a command's required primary output stream
// (such as stdout for version or --json deliverables) was not provided.
var ErrOutputUnavailable = errors.New("output writer is unavailable")

// WriteJSON encodes value as a single JSON record on dst. Unlike LineOutput
// diagnostics, JSON output is a primary command deliverable and fails closed
// when dst is nil or encoding/writing fails.
func WriteJSON(dst io.Writer, value any) error {
	if dst == nil {
		return ErrOutputUnavailable
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode output: %w", err)
	}
	return writePrimaryBytes(dst, append(payload, '\n'))
}

// WriteOutputLine writes one complete primary output line to dst, failing
// closed when dst is nil or the write fails.
func WriteOutputLine(dst io.Writer, line string) error {
	if dst == nil {
		return ErrOutputUnavailable
	}
	return writePrimaryBytes(dst, []byte(line+"\n"))
}

func writePrimaryBytes(dst io.Writer, payload []byte) error {
	written, err := dst.Write(payload)
	if err == nil && written != len(payload) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	return nil
}

// IsHelpFlag reports whether token is a standard flag-style help spelling.
func IsHelpFlag(token string) bool {
	return token == "-h" || token == "-help" || token == "--help"
}

// IsHelpToken reports whether token is a help verb or flag spelling.
func IsHelpToken(token string) bool {
	return token == "help" || IsHelpFlag(token)
}

// IsVersionFlag reports whether token is a standard flag-style version spelling.
// Lowercase -v is intentionally excluded because subcommands reserve it for --verbose.
func IsVersionFlag(token string) bool {
	return token == "-V" || token == "-version" || token == "--version"
}

// IsVersionToken reports whether token is a version verb or flag spelling.
func IsVersionToken(token string) bool {
	return token == "version" || IsVersionFlag(token)
}
