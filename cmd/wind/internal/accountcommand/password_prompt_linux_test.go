//go:build linux

package accountcommand

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const promptDeadline = 5 * time.Second

// abandonedTerminals keeps the descriptors of a cancelled prompt open for the
// life of the test binary. Cancellation abandons a blocked read on the slave by
// design; closing the descriptor would let a later test's pty reuse its number
// and be restored or read by that stale read.
var abandonedTerminals []*os.File

func openPTY(t *testing.T, abandoned bool) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("pseudo-terminals unavailable: %v", err)
	}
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
	if abandoned {
		abandonedTerminals = append(abandonedTerminals, master, slave)
	} else {
		t.Cleanup(func() { _ = slave.Close(); _ = master.Close() })
	}
	return master, slave
}

func echoEnabled(t *testing.T, terminal *os.File) bool {
	t.Helper()
	termios, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return termios.Lflag&unix.ECHO != 0
}

func waitForEcho(t *testing.T, terminal *os.File, want bool) {
	t.Helper()
	deadline := time.Now().Add(promptDeadline)
	for echoEnabled(t, terminal) != want {
		if time.Now().After(deadline) {
			t.Fatalf("terminal ECHO did not become %t", want)
		}
		time.Sleep(time.Millisecond)
	}
}

// A cancelled password prompt abandons the blocked terminal read, and the CLI
// exits without that read ever returning. The user's shell must not inherit a
// terminal that no longer echoes typed input.
func TestPasswordPromptCancellationRestoresTerminalEcho(t *testing.T) {
	_, slave := openPTY(t, true)
	runner := Runner{Input: slave, Output: &lines{}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runner.password(ctx, false)
		done <- err
	}()
	waitForEcho(t, slave, false)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("password err=%v, want context.Canceled", err)
		}
	case <-time.After(promptDeadline):
		t.Fatal("cancelled password prompt did not return")
	}
	if !echoEnabled(t, slave) {
		t.Fatal("terminal echo stayed disabled after the password prompt was cancelled")
	}
}

func TestPasswordPromptRestoresTerminalEchoAfterEntry(t *testing.T) {
	master, slave := openPTY(t, false)
	runner := Runner{Input: slave, Output: &lines{}}
	type outcome struct {
		secret string
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		secret, err := runner.password(t.Context(), false)
		done <- outcome{secret, err}
	}()
	waitForEcho(t, slave, false)
	if _, err := master.WriteString("hunter2\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.secret != "hunter2" {
			t.Fatalf("secret=%q err=%v", got.secret, got.err)
		}
	case <-time.After(promptDeadline):
		t.Fatal("password entry did not complete")
	}
	if !echoEnabled(t, slave) {
		t.Fatal("terminal echo stayed disabled after password entry")
	}
}
