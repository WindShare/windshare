package commandinput

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type fakeTerminal struct {
	secret   []byte
	err      error
	block    chan struct{}
	restored int
}

func (terminal *fakeTerminal) ReadSecret() ([]byte, error) {
	if terminal.block != nil {
		<-terminal.block
	}
	return terminal.secret, terminal.err
}

func (terminal *fakeTerminal) Restore() { terminal.restored++ }

func opensTerminal(terminal terminalLine) func(io.Reader) (terminalLine, bool) {
	return func(io.Reader) (terminalLine, bool) { return terminal, true }
}

func noTerminal(io.Reader) (terminalLine, bool) { return nil, false }

func TestReadSecretLineUsesNoEchoReadOnTerminal(t *testing.T) {
	// The input reader would yield a different value, proving the terminal path
	// does not read the echoing stream.
	terminal := &fakeTerminal{secret: []byte("typed-secret")}
	got, err := readSecretLine(context.Background(), strings.NewReader("echoed\n"), opensTerminal(terminal))
	if err != nil || got != "typed-secret" {
		t.Fatalf("got %q, %v", got, err)
	}
	if terminal.restored != 1 {
		t.Fatalf("terminal restored %d times, want 1", terminal.restored)
	}
}

func TestReadSecretLineRestoresTerminalWhenCancelled(t *testing.T) {
	terminal := &fakeTerminal{block: make(chan struct{})}
	defer close(terminal.block)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readSecretLine(ctx, strings.NewReader(""), opensTerminal(terminal)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v want context.Canceled", err)
	}
	if terminal.restored != 1 {
		t.Fatalf("terminal restored %d times, want 1", terminal.restored)
	}
}

func TestReadSecretLineReportsTerminalReadFailure(t *testing.T) {
	failure := errors.New("terminal closed")
	got, err := readSecretLine(context.Background(), strings.NewReader(""), opensTerminal(&fakeTerminal{err: failure}))
	if !errors.Is(err, failure) || got != "" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestReadSecretLineReadsRedirectedInputAsLine(t *testing.T) {
	got, err := readSecretLine(context.Background(), strings.NewReader("piped\nrest"), noTerminal)
	if err != nil || got != "piped\n" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = readSecretLine(context.Background(), strings.NewReader("no-newline"), noTerminal)
	if !errors.Is(err, io.EOF) || got != "no-newline" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := readSecretLine(context.Background(), nil, noTerminal); !errors.Is(err, ErrInputUnavailable) {
		t.Fatalf("nil input err=%v", err)
	}
}

func TestReadSecretLineTreatsNonTerminalFilesAsRedirected(t *testing.T) {
	got, err := ReadSecretLine(context.Background(), strings.NewReader("plain\n"))
	if err != nil || got != "plain\n" {
		t.Fatalf("got %q, %v", got, err)
	}
}
