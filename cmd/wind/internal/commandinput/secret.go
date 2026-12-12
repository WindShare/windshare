package commandinput

import (
	"bufio"
	"context"
	"io"

	"golang.org/x/term"
)

// terminalLine is the injectable terminal boundary for secret input.
type terminalLine interface {
	// ReadSecret returns one line typed without echo.
	ReadSecret() ([]byte, error)
	// Restore returns the terminal to its pre-prompt mode. It is separate from
	// ReadSecret because a cancelled prompt abandons the blocked read, whose own
	// deferred restore may then never run before the process exits.
	Restore()
}

// ReadSecretLine reads one line that holds a capability secret. On an
// interactive terminal the typed or pasted text is not echoed, so it does not
// linger on screen or in scrollback, matching how the CLI keeps these values out
// of its diagnostics. Redirected input has nothing to echo and is read as a
// plain line.
func ReadSecretLine(ctx context.Context, input io.Reader) (string, error) {
	return readSecretLine(ctx, input, openTerminalLine)
}

func readSecretLine(ctx context.Context, input io.Reader, open func(io.Reader) (terminalLine, bool)) (string, error) {
	if terminal, ok := open(input); ok {
		defer terminal.Restore()
		secret, err := Read(ctx, terminal.ReadSecret)
		// Best effort only: string(secret) below already copies the bytes.
		defer clear(secret)
		return string(secret), err
	}
	if input == nil {
		return "", ErrInputUnavailable
	}
	return ReadLine(ctx, bufio.NewReader(input))
}

type osTerminalLine struct {
	fd    int
	state *term.State
}

func openTerminalLine(input io.Reader) (terminalLine, bool) {
	file, ok := input.(interface{ Fd() uintptr })
	if !ok {
		return nil, false
	}
	fd := int(file.Fd())
	if !term.IsTerminal(fd) {
		return nil, false
	}
	// A GetState failure is deliberately ignored: the read can still proceed
	// without echo, and a nil state only makes Restore a no-op.
	state, _ := term.GetState(fd)
	return osTerminalLine{fd: fd, state: state}, true
}

func (line osTerminalLine) ReadSecret() ([]byte, error) { return term.ReadPassword(line.fd) }

func (line osTerminalLine) Restore() {
	if line.state != nil {
		_ = term.Restore(line.fd, line.state)
	}
}
