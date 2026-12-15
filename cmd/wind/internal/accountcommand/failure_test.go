package accountcommand

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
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
		{"unreachable service", closedLoopbackURL(t), []string{"login", "alice", "--password-stdin"}, "secret-password", "Account: Could not reach the account service. Check your network or proxy settings and try again.\n"},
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

// commandErrorCodes returns every code account.CommandErrorCode can produce by
// reading its source, so a code added there fails this test until classified.
func commandErrorCodes(t *testing.T) map[string]bool {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "../../../../engine/account/commands.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Fault kinds and reasons that appear as literals but are not returned codes.
	notCodes := map[string]bool{"denied": true, "credentials": true, "invalid": true}
	codes := map[string]bool{}
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "CommandErrorCode" {
			continue
		}
		ast.Inspect(function, func(node ast.Node) bool {
			if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING {
				value, _ := strconv.Unquote(literal.Value)
				if !notCodes[value] {
					codes[value] = true
				}
			}
			return true
		})
	}
	if len(codes) < 10 {
		t.Fatalf("found only %d codes; the CommandErrorCode source layout changed", len(codes))
	}
	return codes
}

func TestEveryReachableCommandErrorCodeHasAMessage(t *testing.T) {
	// account_operation_failed is the catch-all whose original text is kept.
	// The nickname codes are returned by the service API but no CLI command edits a nickname.
	exempt := map[string]bool{"account_operation_failed": true, "invalid_nickname": true, "nickname_cooldown": true}
	codes := commandErrorCodes(t)
	for code := range codes {
		if _, ok := failureMessages[code]; !ok && !exempt[code] {
			t.Errorf("code %q has no failure message; add one or exempt it with a reason", code)
		}
	}
	for code := range failureMessages {
		if !codes[code] {
			t.Errorf("failureMessages has %q, which CommandErrorCode never returns", code)
		}
		if exempt[code] {
			t.Errorf("code %q is exempt but still has a message", code)
		}
	}
}

func TestFailureMessageNamesTheStorageFileOnlyWhenTheErrorCarriesIt(t *testing.T) {
	withPath := fmt.Errorf("%w: %w", account.ErrUnreadableState, &fs.PathError{Op: "open", Path: "/home/u/account.json", Err: fs.ErrPermission})
	if got, want := failureMessage(withPath), failureMessages["account_storage_error"]+" File: /home/u/account.json"; got != want {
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
