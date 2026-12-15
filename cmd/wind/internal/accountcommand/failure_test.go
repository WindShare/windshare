package accountcommand

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/core/serviceauthority"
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

// accountServer answers every account request with the given status and body.
func accountServer(t *testing.T, status int, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// TestAccountCommandFailuresDescribeTheRecoveryNotTheAuthorityProtocol drives a
// real account service so the failures are the genuine typed errors rather than
// test doubles. Servers are local httptest instances; no external request is made.
func TestAccountCommandFailuresDescribeTheRecoveryNotTheAuthorityProtocol(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		url      string
		args     []string
		password string
		want     string
	}{
		{"local validation rejects the password", closedLoopbackURL(t), []string{"login", "alice", "--password-stdin"}, "", "Account: Check your username and password and try again.\n"},
		{"server rejects the credentials", accountServer(t, http.StatusForbidden, `{"kind":"denied","reason":"credentials"}`), []string{"login", "alice", "--password-stdin"}, "secret-password", "Account: Check your username and password and try again.\n"},
		{"server denies the request", accountServer(t, http.StatusForbidden, `{"kind":"denied","reason":"other"}`), []string{"login", "alice", "--password-stdin"}, "secret-password", "Account: The account service denied this request.\n"},
		{"server rate limits", accountServer(t, http.StatusTooManyRequests, `{"kind":"rate_limited"}`), []string{"login", "alice", "--password-stdin"}, "secret-password", "Account: Too many attempts. Try again later.\n"},
		{"malformed username", closedLoopbackURL(t), []string{"login", "Bad Name!", "--password-stdin"}, "secret-password", "Account: Check the details you entered and try again.\n"},
		{"unreachable service", closedLoopbackURL(t), []string{"login", "alice", "--password-stdin"}, "secret-password", "Account: Could not reach the account service. Check your network or proxy settings and try again. (connection refused)\n"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			service, err := account.New(account.Config{URL: scenario.url, Root: [32]byte{1}, Store: &account.MemoryStore{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(service.Close)
			output := &lines{}
			runner := Runner{Service: service, Output: output, Input: strings.NewReader(scenario.password + "\n")}
			if code := runner.Run(context.Background(), scenario.args); code != command.ExitFailure {
				t.Fatalf("exit=%d want=%d output=%q", code, command.ExitFailure, output.String())
			}
			got := output.String()
			if got != scenario.want {
				t.Fatalf("output=%q want=%q", got, scenario.want)
			}
			for _, leaked := range []string{"http", "127.0.0.1", "authority", "device", "official"} {
				if strings.Contains(strings.ToLower(got), leaked) {
					t.Fatalf("output %q leaks %q", got, leaked)
				}
			}
		})
	}
}

func TestEveryReachableCommandErrorCodeHasAMessage(t *testing.T) {
	// account_operation_failed is the catch-all whose original text is kept.
	// The nickname codes are returned by the service API but no CLI command edits a nickname.
	exempt := map[string]bool{"account_operation_failed": true, "invalid_nickname": true, "nickname_cooldown": true}
	codes := map[string]bool{}
	for _, code := range account.CommandErrorCodes() {
		codes[code] = true
		if _, ok := failureMessages[code]; !ok && !exempt[code] {
			t.Errorf("code %q has no failure message; add one or exempt it with a reason", code)
		}
	}
	for code := range failureMessages {
		if !codes[code] {
			t.Errorf("failureMessages has %q, which CommandErrorCodes does not list", code)
		}
		if exempt[code] {
			t.Errorf("code %q is exempt but still has a message", code)
		}
	}
}

func TestUnreachableFailureNamesOnlyAFixedReasonCategory(t *testing.T) {
	const secret = "user:hunter2@proxy.internal.example:8080"
	wrap := func(inner error) error {
		return &url.Error{Op: "Post", URL: "https://" + secret + "/v1/accounts", Err: inner}
	}
	for _, scenario := range []struct {
		name string
		err  error
		want string
	}{
		{"timeout", wrap(context.DeadlineExceeded), " (timed out)"},
		{"net timeout", wrap(&net.OpError{Op: "dial", Err: timeoutError{}}), " (timed out)"},
		{"dns", wrap(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: secret}}), " (DNS lookup failed)"},
		{"dns timeout is still dns", wrap(&net.DNSError{Err: "i/o timeout", Name: secret, IsTimeout: true}), " (DNS lookup failed)"},
		{"unknown authority", wrap(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), " (TLS certificate error)"},
		{"hostname mismatch", wrap(x509.HostnameError{Host: secret}), " (TLS certificate error)"},
		{"refused", wrap(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), " (connection refused)"},
		{"proxy", wrap(&net.OpError{Op: "proxyconnect", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), " (proxy error)"},
		{"unclassified", wrap(errors.New("boom " + secret)), ""},
		{"canceled", wrap(context.Canceled), ""},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			got := failureMessage(scenario.err)
			want := failureMessages["account_service_unreachable"] + scenario.want
			if got != want {
				t.Fatalf("got %q want %q", got, want)
			}
			for _, leaked := range []string{"hunter2", "proxy.internal", "https", "8080"} {
				if strings.Contains(got, leaked) {
					t.Fatalf("%q leaks %q", got, leaked)
				}
			}
		})
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestStorageFailureNeverSuggestsDeletingWhenTheFileMayHoldCredentials(t *testing.T) {
	mismatch := fmt.Errorf("%w: %w", account.ErrInvalidState, serviceauthority.ErrSignature)
	got := failureMessage(mismatch)
	if !strings.Contains(got, "Back it up") || strings.Contains(got, "remove it and") || strings.Contains(strings.ToLower(got), "delete") {
		t.Fatalf("signature failure advice %q must be backup-and-check only", got)
	}
	denied := fmt.Errorf("%w: %w", account.ErrUnreadableState, &fs.PathError{Op: "open", Path: "/home/u/account.json", Err: fs.ErrPermission})
	if got := failureMessage(denied); strings.Contains(got, "remove") || !strings.Contains(got, "permission denied") {
		t.Fatalf("permission failure advice %q", got)
	}
	if got := failureMessage(account.ErrInvalidState); !strings.Contains(got, "Back it up") {
		t.Fatalf("generic storage advice %q lacks the backup step", got)
	}
}

func TestRejectedCodeNamesTheCommandThatRequestsANewOne(t *testing.T) {
	want := "The code is invalid or has expired. Run wind account email <address> to request a new one."
	if got := failureMessages["email_code_rejected"]; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestFailureMessageNamesTheStorageFileOnlyWhenTheErrorCarriesIt(t *testing.T) {
	withPath := fmt.Errorf("%w: %w", account.ErrUnreadableState, &fs.PathError{Op: "open", Path: "/home/u/account.json", Err: fs.ErrPermission})
	if got, want := failureMessage(withPath), "Local account file cannot be read (permission denied). Check its permissions and retry. File: /home/u/account.json"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got := failureMessage(account.ErrInvalidState); got != failureMessages["account_storage_error"] {
		t.Fatalf("pathless storage error described as %q", got)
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
