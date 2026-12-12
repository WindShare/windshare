//go:build linux

package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openPTY returns the master and slave ends of a pseudo-terminal.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("pseudo-terminals unavailable: %v", err)
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skipf("unlock pty: %v", err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skipf("pty number: %v", err)
	}
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("open pty slave: %v", err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

const keyPrompt = "Link has no key; enter the key string (input hidden): "

func TestInteractiveKeyPromptDoesNotEchoKeyOnTerminal(t *testing.T) {
	capability := newSemanticCapability(t, "wss://relay.example")
	bare, keyString, err := capability.SplitURL("https://app.example")
	if err != nil {
		t.Fatal(err)
	}
	master, slave := openPTY(t)
	app := &App{Stdout: &bytes.Buffer{}, Stderr: slave, Stdin: slave}

	var echoed strings.Builder
	var echoMu sync.Mutex
	snapshot := func() string {
		echoMu.Lock()
		defer echoMu.Unlock()
		return echoed.String()
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		buffer := make([]byte, 256)
		for {
			n, err := master.Read(buffer)
			echoMu.Lock()
			echoed.Write(buffer[:n])
			echoMu.Unlock()
			if err != nil {
				return
			}
		}
	}()

	resolved := make(chan error, 1)
	var got any
	go func() {
		link, err := app.resolveLink(context.Background(), bare, "")
		got = link
		resolved <- err
	}()
	// The prompt is written before the terminal leaves echo mode; typing earlier
	// would race the mode switch and could be echoed by the line discipline, so
	// wait until the line discipline reports ECHO cleared.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(snapshot(), "enter the key string") {
		if time.Now().After(deadline) {
			t.Fatal("key prompt was not shown")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for {
		termios, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
		if err != nil {
			t.Fatal(err)
		}
		if termios.Lflag&unix.ECHO == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("terminal echo was not disabled")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := master.WriteString(keyString + "\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-resolved:
		if err != nil || !reflect.DeepEqual(got, any(capability)) {
			t.Fatalf("resolve err=%v link=%+v", err, got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("key entry did not complete")
	}
	time.Sleep(50 * time.Millisecond)
	output := snapshot()
	if strings.Contains(output, keyString) {
		t.Fatalf("terminal echoed the capability key: %q", output)
	}
	// The prompt record already ends its line, so the hidden entry and whatever
	// prints next start on a fresh line; an extra newline here would leave a
	// blank line before the next output.
	if want := keyPrompt + "\r\n"; output != want {
		t.Fatalf("terminal output = %q, want exactly %q", output, want)
	}
}

type lockedBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (buffer *lockedBuffer) Write(p []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.data.Write(p)
}

func (buffer *lockedBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.data.String()
}
