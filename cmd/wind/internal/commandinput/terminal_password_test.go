package commandinput

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
)

type testTerminal struct {
	io.Reader
	prepareErr, restoreErr error
	entries, restores      int
}

func (t *testTerminal) enterPasswordMode() (func() error, error) {
	t.entries++
	if t.prepareErr != nil {
		return nil, t.prepareErr
	}
	return func() error {
		t.restores++
		return t.restoreErr
	}, nil
}

func TestTerminalPasswordCancellationWhileReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		input, writer := io.Pipe()
		defer input.Close()
		defer writer.Close()
		terminal := &testTerminal{Reader: input}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := readTerminalPassword(ctx, terminal, nil)
			done <- err
		}()
		// Wait for the actual read to block, independently of OS scheduling.
		synctest.Wait()
		if terminal.entries != 1 || terminal.restores != 0 {
			t.Fatal("expected active password mode during blocked read")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || terminal.restores != 1 {
			t.Fatalf("cancel returned err=%v, restores=%d", err, terminal.restores)
		}
		if _, err := writer.Write([]byte{'x'}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if terminal.entries != 1 || terminal.restores != 1 {
			t.Fatal("late input changed terminal mode again")
		}
	})
}

func TestTerminalPasswordSetupFailuresDoNotPrompt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	terminal := &testTerminal{prepareErr: errors.New("get mode failed")}
	unexpected := func() error {
		t.Fatal("prompt shown without password mode")
		return nil
	}
	if _, err := readTerminalPassword(ctx, terminal, unexpected); !errors.Is(err, context.Canceled) || terminal.entries != 0 {
		t.Fatalf("pre-cancelled prompt err=%v, entries=%d", err, terminal.entries)
	}
	if _, err := readTerminalPassword(t.Context(), terminal, unexpected); !errors.Is(err, terminal.prepareErr) || terminal.restores != 0 {
		t.Fatalf("setup failure err=%v, restores=%d", err, terminal.restores)
	}
}

func TestTerminalPasswordPromptFailure(t *testing.T) {
	promptErr := errors.New("prompt unavailable")
	restoreErr := errors.New("restore failed")
	// No reader: a failed prompt must not start a read, even with a live context.
	terminal := &testTerminal{restoreErr: restoreErr}
	secret, err := readTerminalPassword(t.Context(), terminal, func() error { return promptErr })
	if secret != nil || !errors.Is(err, promptErr) || !errors.Is(err, restoreErr) || terminal.restores != 1 {
		t.Fatalf("failed prompt returned %d bytes, err=%v, restores=%d", len(secret), err, terminal.restores)
	}
}

func TestTerminalPasswordRestoreFailure(t *testing.T) {
	restoreErr := errors.New("restore failed")
	readErr := errors.New("read failed")
	for _, tc := range []struct {
		name   string
		input  io.Reader
		cancel bool
		want   error
	}{
		{"after entry", strings.NewReader("sample" + string(passwordEnter)), false, nil},
		{"after read failure", iotest.ErrReader(readErr), false, readErr},
		{"on immediate cancellation", nil, true, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			terminal := &testTerminal{Reader: tc.input, restoreErr: restoreErr}
			secret, err := readTerminalPassword(ctx, terminal, func() error {
				if tc.cancel {
					cancel()
				}
				return nil
			})
			if secret != nil || !errors.Is(err, restoreErr) || terminal.restores != 1 {
				t.Fatalf("restore failure returned %d bytes, err=%v, restores=%d", len(secret), err, terminal.restores)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("lost original error %v: %v", tc.want, err)
			}
		})
	}
}

func TestPasswordLine(t *testing.T) {
	enter := string(passwordEnter)
	for _, tc := range []struct {
		name, input, want, rest string
		wantErr                 error
	}{
		{"empty", enter, "", "", nil},
		{"preserve spaces and next line", " a b " + enter + "next", " a b ", "next", nil},
		{"backspace", "\bA你\bB" + enter, "AB", "", nil},
		{"partial EOF", "abc", "", "", io.EOF},
		{"empty EOF", "", "", "", io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.NewReader(tc.input)
			got, err := readPasswordLine(t.Context(), input)
			if !errors.Is(err, tc.wantErr) || string(got) != tc.want || input.Len() != len(tc.rest) {
				t.Fatalf("got %q, err=%v, %d unread bytes", got, err, input.Len())
			}
		})
	}
}
