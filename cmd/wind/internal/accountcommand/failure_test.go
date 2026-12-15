package accountcommand

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine/account"
)

// closedLoopbackURL is refused immediately, giving a real transport failure
// without any network access.
func closedLoopbackURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + address
}

// TestAccountCommandFailuresDescribeTheRecoveryNotTheAuthorityProtocol drives a
// real account service so the failures are the genuine typed errors rather than
// test doubles.
func TestAccountCommandFailuresDescribeTheRecoveryNotTheAuthorityProtocol(t *testing.T) {
	url := closedLoopbackURL(t)
	service, err := account.New(account.Config{URL: url, Root: [32]byte{1}, Store: &account.MemoryStore{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)

	for _, scenario := range []struct {
		name     string
		args     []string
		password string
		want     string
	}{
		{"rejected password", []string{"login", "alice", "--password-stdin"}, "", "Account: Check your username and password and try again.\n"},
		{"malformed username", []string{"login", "Bad Name!", "--password-stdin"}, "secret-password", "Account: Check the details you entered and try again.\n"},
		{"unreachable service", []string{"login", "alice", "--password-stdin"}, "secret-password", "Account: The official relay account service is unavailable.\n"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			output := &lines{}
			runner := Runner{Service: service, Output: output, Input: strings.NewReader(scenario.password + "\n")}
			if code := runner.Run(context.Background(), scenario.args); code != command.ExitFailure {
				t.Fatalf("exit=%d want=%d output=%q", code, command.ExitFailure, output.String())
			}
			if got := output.String(); got != scenario.want {
				t.Fatalf("output=%q want=%q", got, scenario.want)
			}
		})
	}
}

func TestFailureMessageKeepsLocallyAuthoredErrors(t *testing.T) {
	for _, err := range []error{
		context.DeadlineExceeded,
		errString("account setup is still pending"),
		errString("authority HTTP 500"),
	} {
		if got := failureMessage(err); got != err.Error() {
			t.Fatalf("failureMessage(%v)=%q, want the original text", err, got)
		}
	}
	if got := failureMessage(account.ErrSuperseded); got != failureMessages["account_changed"] {
		t.Fatalf("superseded account described as %q", got)
	}
	if got := failureMessage(account.ErrInvalidState); got != failureMessages["account_storage_error"] {
		t.Fatalf("invalid local state described as %q", got)
	}
}

type errString string

func (err errString) Error() string { return string(err) }
