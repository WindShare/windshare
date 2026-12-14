package commandinput

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"unicode/utf8"
)

type passwordTerminal interface {
	io.Reader
	enterPasswordMode() (restore func() error, err error)
}

type fileTerminal struct{ *os.File }

// ReadTerminalPassword invokes prompt with echo already disabled. On cancellation,
// the caller must stop using input as for Read. A pending read may outlive the
// prompt, but it never changes terminal settings.
func ReadTerminalPassword(ctx context.Context, input *os.File, prompt func() error) ([]byte, error) {
	if input == nil {
		return nil, ErrInputUnavailable
	}
	// Restoration uses the original OS handle even if the worker has exited.
	defer runtime.KeepAlive(input)
	return readTerminalPassword(ctx, fileTerminal{input}, prompt)
}

func readTerminalPassword(ctx context.Context, terminal passwordTerminal, prompt func() error) (secret []byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	restore, err := terminal.enterPasswordMode()
	if err != nil {
		return nil, fmt.Errorf("prepare terminal for password input: %w", err)
	}
	defer func() {
		if restoreErr := restore(); restoreErr != nil {
			clear(secret)
			secret = nil
			err = errors.Join(err, fmt.Errorf("restore terminal mode: %w", restoreErr))
		}
	}()

	// Only the caller owns the mode. Read can return before its worker even starts.
	if prompt != nil {
		if err := prompt(); err != nil {
			return nil, fmt.Errorf("display password prompt: %w", err)
		}
	}
	secret, err = Read(ctx, func() ([]byte, error) { return readPasswordLine(ctx, terminal) })
	if errors.Is(err, io.EOF) {
		return nil, errors.New("password entry canceled")
	}
	return secret, err
}

// Read one byte at a time so a paste cannot consume the next command. Unix
// canonical mode edits the line, while Windows sends backspace to the reader.
func readPasswordLine(ctx context.Context, input io.Reader) ([]byte, error) {
	var secret []byte
	var key [1]byte
	for {
		if err := ctx.Err(); err != nil {
			clear(secret)
			return nil, err
		}
		if _, err := io.ReadFull(input, key[:]); err != nil {
			// Only Enter confirms an interactive password. EOF can follow
			// a partial line, including during a password change.
			clear(secret)
			return nil, err
		}
		if key[0] == passwordEnter {
			return secret, nil
		}
		switch key[0] {
		case '\r', '\n':
			// Ignore the other half of a CRLF pair.
		case '\b':
			_, size := utf8.DecodeLastRune(secret)
			clear(secret[len(secret)-size:])
			secret = secret[:len(secret)-size]
		default:
			secret = append(secret, key[0])
		}
	}
}
