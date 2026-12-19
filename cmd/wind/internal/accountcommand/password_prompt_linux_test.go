//go:build linux

package accountcommand

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/account"
	"golang.org/x/sys/unix"
)

const promptDeadline = 5 * time.Second

func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("pseudo-terminals unavailable: %v", err)
	}
	t.Cleanup(func() {
		// Hanging up the master releases any pending File.Read. The reader
		// owns a Go file reference and cannot act on a recycled descriptor.
		_ = master.Close()
		if slave != nil {
			_ = slave.Close()
		}
	})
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
	return master, slave
}

func terminalMode(t *testing.T, terminal *os.File) unix.Termios {
	t.Helper()
	mode, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return *mode
}

type onPasswordPrompt func()

func (onPasswordPrompt) WriteLines(...string) {}

func (prompt onPasswordPrompt) WritePrompt(context.Context, string) error {
	prompt()
	return nil
}

func TestPasswordPromptCancellationRestoresTerminalEcho(t *testing.T) {
	_, slave := openPTY(t)
	original := terminalMode(t, slave)
	ready := make(chan struct{})
	runner := Runner{Input: slave, Output: onPasswordPrompt(func() { close(ready) })}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runner.password(ctx, false)
		done <- err
	}()
	deadline := time.After(promptDeadline)
	select {
	case <-ready:
		if terminalMode(t, slave).Lflag&unix.ECHO != 0 {
			t.Fatal("terminal echo stayed enabled")
		}
	case err := <-done:
		t.Fatalf("prompt returned before cancellation: %v", err)
	case <-deadline:
		t.Fatal("password prompt did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("password err=%v, want context.Canceled", err)
		}
	case <-deadline:
		t.Fatal("cancelled password prompt did not return")
	}
	if terminalMode(t, slave) != original {
		t.Fatal("terminal mode changed after cancellation")
	}
}

func TestPasswordPromptImmediateCancellation(t *testing.T) {
	_, slave := openPTY(t)
	original := terminalMode(t, slave)
	ctx, cancel := context.WithTimeout(t.Context(), promptDeadline)
	defer cancel()
	// Exercise the earliest possible response to the prompt, before dispatch
	// of the blocking read. The terminal must already be in password mode.
	runner := Runner{Input: slave, Output: onPasswordPrompt(func() {
		if terminalMode(t, slave).Lflag&unix.ECHO != 0 {
			t.Fatal("prompt became visible before echo was disabled")
		}
		cancel()
	})}
	if _, err := runner.password(ctx, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("password err=%v, want context.Canceled", err)
	}
	if terminalMode(t, slave) != original {
		t.Fatal("terminal mode changed after immediate cancellation")
	}
}

func TestPasswordPromptEOFDoesNotSubmitPartialPassword(t *testing.T) {
	master, slave := openPTY(t)
	original := terminalMode(t, slave)
	service := &commandService{value: account.Snapshot{Selection: account.Selected, State: account.Ready, Account: "active-account"}}
	runner := Runner{Service: service, Input: slave, Output: onPasswordPrompt(func() {
		// In canonical mode the first EOF releases the pending bytes. The
		// second makes the next read return EOF without an Enter key.
		eof := original.Cc[unix.VEOF]
		if _, err := master.Write(append([]byte("unfinished password"), eof, eof)); err != nil {
			t.Fatal(err)
		}
	})}
	ctx, cancel := context.WithTimeout(t.Context(), promptDeadline)
	defer cancel()
	err := runner.setPassword(ctx, "alice", false)
	if err == nil || ctx.Err() != nil || service.action != "" {
		t.Fatalf("partial password err=%v, ctx=%v, action=%q", err, ctx.Err(), service.action)
	}
	if terminalMode(t, slave) != original {
		t.Fatal("terminal mode changed after EOF")
	}
}

func TestPasswordPromptRestoresTerminalModeAfterEntry(t *testing.T) {
	for _, startRaw := range []bool{false, true} {
		t.Run(fmt.Sprintf("raw=%t", startRaw), func(t *testing.T) {
			master, slave := openPTY(t)
			if startRaw {
				mode := terminalMode(t, slave)
				mode.Lflag &^= unix.ECHO | unix.ICANON | unix.ISIG
				mode.Iflag &^= unix.ICRNL
				if err := unix.IoctlSetTermios(int(slave.Fd()), unix.TCSETS, &mode); err != nil {
					t.Fatal(err)
				}
			}
			original := terminalMode(t, slave)
			runner := Runner{Input: slave, Output: onPasswordPrompt(func() {
				mode := terminalMode(t, slave)
				if mode.Lflag&unix.ECHO != 0 || mode.Lflag&unix.ISIG == 0 || mode.Lflag&unix.ICANON == 0 {
					t.Fatal("expected hidden input with interrupts and line editing enabled")
				}
				if _, err := master.WriteString("hunter2\r"); err != nil {
					t.Fatal(err)
				}
			})}
			ctx, cancel := context.WithTimeout(t.Context(), promptDeadline)
			defer cancel()
			secret, err := runner.password(ctx, false)
			if err != nil || secret != "hunter2" {
				t.Fatalf("password entry failed: %v", err)
			}
			if terminalMode(t, slave) != original {
				t.Fatal("terminal mode changed after password entry")
			}
		})
	}
}
