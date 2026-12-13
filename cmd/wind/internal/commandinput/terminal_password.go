package commandinput

import (
	"context"

	"golang.org/x/term"
)

// ReadTerminalPassword reads one line from the terminal on fd without echo.
//
// term.ReadPassword restores the terminal only when its own read returns. A
// cancelled prompt abandons that blocked read (see Read), and the CLI then
// exits without ever letting it return, which would leave the user's terminal
// with echo disabled. The pre-prompt mode is therefore restored here, on every
// exit path, instead of trusting the abandoned read to do it.
//
// Known residual window: if ctx is cancelled before the worker goroutine has
// run term.ReadPassword far enough to disable echo, the deferred Restore runs
// first and the abandoned read then turns echo off afterwards. The window is
// very narrow and is deliberately not closed, to avoid extra machinery.
//
// As with Read, after cancellation the caller must not reuse fd: the abandoned
// goroutine writes back the terminal state it observed on entry whenever its
// read eventually returns.
func ReadTerminalPassword(ctx context.Context, fd int) ([]byte, error) {
	// A GetState failure only means there is nothing to restore; the read itself
	// reports a descriptor that is not a usable terminal.
	if state, err := term.GetState(fd); err == nil {
		defer func() { _ = term.Restore(fd, state) }()
	}
	return Read(ctx, func() ([]byte, error) { return term.ReadPassword(fd) })
}
