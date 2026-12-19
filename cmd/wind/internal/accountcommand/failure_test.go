package accountcommand

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account"
)

type accountClient func(*http.Request) (*http.Response, error)

func (client accountClient) Do(request *http.Request) (*http.Response, error) {
	return client(request)
}

func reply(status int, body string) accountClient {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func savedAccount(t *testing.T) *account.MemoryStore {
	t.Helper()
	store := &account.MemoryStore{}
	_, err := store.Update(t.Context(), func(account.Record) (account.Record, error) {
		return account.Record{Credential: &account.Credential{Account: [16]byte{1}, ID: [16]byte{2}, Secret: "test-device"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func runAccount(t *testing.T, store account.Store, client accountClient, args ...string) string {
	t.Helper()
	service, err := account.New(account.Config{URL: "https://account.invalid", Root: [32]byte{1}, Store: store, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	out := &lines{}
	runner := Runner{Service: service, Output: out, Input: strings.NewReader("test-password\n")}
	want := command.ExitFailure
	if args[0] == "status" {
		want = command.ExitOK
	}
	if code := runner.Run(t.Context(), args); code != want {
		t.Fatalf("%v exit = %d, want %d: %s", args, code, want, out)
	}
	got := out.String()
	for _, raw := range []string{"test-password", "test-device", "account.invalid", "account authority:", "private-detail"} {
		if strings.Contains(got, raw) {
			t.Fatalf("%v exposed %q: %s", args, raw, got)
		}
	}
	return got
}

func TestCredentialRecoveryDependsOnAuthenticationMethod(t *testing.T) {
	client := reply(http.StatusForbidden, `{"kind":"denied","reason":"credentials"}`)
	got := runAccount(t, nil, client, "login", "alice", "--password-stdin")
	if !strings.Contains(got, "password") || strings.Contains(got, "device") {
		t.Fatalf("login did not identify password authentication: %s", got)
	}
	for _, args := range [][]string{{"refresh"}, {"revoke", "AAAAAAAAAAAAAAAAAAAAAA"}} {
		got = runAccount(t, savedAccount(t), client, args...)
		if !strings.Contains(got, "device") || !strings.Contains(got, loginCommand) || !strings.Contains(got, "--relay") {
			t.Fatalf("%v should recover the device credential: %s", args, got)
		}
	}
}

type failedUpdate struct {
	account.Store
	err error
}

func (store failedUpdate) Update(context.Context, func(account.Record) (account.Record, error)) (account.Record, error) {
	return account.Record{}, store.err
}

func TestRefreshReportsBothRevocationAndPersistenceFailure(t *testing.T) {
	client := reply(http.StatusForbidden, `{"kind":"denied","reason":"credential_revoked"}`)
	for _, test := range []struct {
		err  error
		hint string
	}{
		{&fs.PathError{Op: "open", Path: "account.json.lock", Err: fs.ErrPermission}, "account.json.lock"},
		{syscall.ENOSPC, "disk space"},
		{errors.New("private-detail"), "save"},
	} {
		got := runAccount(t, failedUpdate{savedAccount(t), test.err}, client, "refresh")
		if !strings.Contains(got, "revoked") || !strings.Contains(got, test.hint) || strings.Contains(got, "read the local account") {
			t.Fatalf("refresh lost a cause or blamed reads: %s", got)
		}
	}
}

func TestIssuerMismatchKeepsCredentialsAcrossCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	const record = `{"issuer":"other","credential":{"secret":"test-device"}}`
	if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	noRequest := func(*http.Request) (*http.Response, error) {
		t.Error("issuer mismatch reached the network")
		return nil, errors.New("unexpected request")
	}
	for _, args := range [][]string{
		{"status"}, {"refresh"}, {"register"}, {"resume"}, {"email", "alice@example.test"}, {"verify", "123456"},
		{"login", "alice", "--password-stdin"}, {"password", "alice", "--password-stdin"}, {"revoke", "AAAAAAAAAAAAAAAAAAAAAA"},
	} {
		got := runAccount(t, account.FileStore{Path: path}, noRequest, args...)
		if !strings.Contains(got, "another service") || strings.Contains(got, "remove") || strings.Contains(got, "delete") {
			t.Fatalf("%v gave unsafe issuer guidance: %s", args, got)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != record {
		t.Fatalf("stored account changed: %v", err)
	}
}

func TestCommandFailureDoesNotPrintServiceDetails(t *testing.T) {
	dns := func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Post", URL: "https://private-detail@account.invalid", Err: &net.DNSError{Name: "private-detail"}}
	}
	for _, test := range []struct {
		action string
		client accountClient
		hint   string
	}{
		{"register", dns, "DNS"},
		{"refresh", dns, "DNS"},
		{"refresh", reply(http.StatusForbidden, `{"kind":"denied","reason":"account_blocked"}`), "blocked"},
		{"refresh", reply(http.StatusForbidden, `{"kind":"denied","reason":"private-detail"}`), "denied"},
		{"refresh", reply(http.StatusPreconditionRequired, `{"kind":"verification","reason":"private-detail"}`), "response"},
		{"refresh", reply(http.StatusInternalServerError, "private-detail"), "500"},
		{"refresh", reply(http.StatusOK, "private-detail"), "response"},
	} {
		var store account.Store
		if test.action == "refresh" {
			store = savedAccount(t)
		}
		got := runAccount(t, store, test.client, test.action)
		if !strings.Contains(got, test.hint) {
			t.Fatalf("%s missing %s: %s", test.action, test.hint, got)
		}
	}
	if got := failureMessage(fmt.Errorf("private-detail: %w", io.ErrUnexpectedEOF), account.Snapshot{}); strings.Contains(got, "private-detail") {
		t.Fatalf("unknown failure fell back to raw output: %q", got)
	}
}

func TestVerifyOnlyRequestsAnotherEmailWhenNeeded(t *testing.T) {
	for _, test := range []struct {
		status int
		kind   string
		renew  bool
	}{
		{http.StatusBadRequest, "email_code_rejected", true},
		{http.StatusTooManyRequests, "rate_limited", false},
	} {
		store := &account.MemoryStore{}
		_, err := store.Update(t.Context(), func(account.Record) (account.Record, error) {
			return account.Record{Registration: &account.RegistrationStep{Challenge: account.Challenge{Mode: "email", DeliveryRevision: 1, ID: "test-challenge"}}}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		got := runAccount(t, store, reply(test.status, fmt.Sprintf(`{"kind":%q}`, test.kind)), "verify", "123456")
		if strings.Contains(got, "wind account email") != test.renew {
			t.Fatalf("%s: %s", test.kind, got)
		}
	}
}

func TestStatusDoesNotReferUsersBackToStatus(t *testing.T) {
	store := savedAccount(t)
	if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
		record.Denial = "unknown_account"
		record.Credential.Username = "alice"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	got := runAccount(t, store, nil, "status")
	if strings.Contains(got, "wind account status") || !strings.Contains(got, "wind account login") {
		t.Fatalf("no next step for unknown account: %s", got)
	}
}

func TestStatusKeepsBothOptionsWhenLoginIsUnknown(t *testing.T) {
	store := savedAccount(t)
	if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
		record.Denial = "credential_revoked"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	got := runAccount(t, store, nil, "status")
	if !strings.Contains(got, loginCommand) || !strings.Contains(got, "--relay") {
		t.Fatalf("missing a recovery option for an account without a saved username: %s", got)
	}
}

func TestStoragePathIsLocalToHumanOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private-location.account.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	store := account.FileStore{Path: path}
	if text := runAccount(t, store, nil, "status"); !strings.Contains(text, path) {
		t.Fatalf("missing repair path: %q", text)
	}
	service, err := account.New(account.Config{URL: "https://account.invalid", Root: [32]byte{1}, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	var encoded strings.Builder
	runner := Runner{Service: service, JSONOutput: &encoded}
	if code := runner.Run(t.Context(), []string{"status", "--json"}); code != command.ExitOK {
		t.Fatal(code)
	}
	var status account.Snapshot
	if err := json.Unmarshal([]byte(encoded.String()), &status); err != nil || status.Failure.Storage.Kind != account.StorageInvalid ||
		strings.Contains(encoded.String(), filepath.Base(path)) {
		t.Fatalf("expected a path-free storage classification: %v %s", err, encoded.String())
	}
}

func TestConfirmedRevocationDoesNotRecommendRevokingAgain(t *testing.T) {
	store := failedUpdate{savedAccount(t), syscall.ENOSPC}
	got := runAccount(t, store, reply(http.StatusOK, "{}"), "revoke", "AgAAAAAAAAAAAAAAAAAAAA")
	if !strings.Contains(got, "revoked") || !strings.Contains(got, "disk space") || strings.Contains(got, "retry") {
		t.Fatalf("lost the confirmed change or suggested repeating it: %s", got)
	}
}

func TestEmailLimitReportsTheWaitWithoutResending(t *testing.T) {
	for _, test := range []struct {
		seconds uint64
		hint    string
	}{
		{0, "later"}, {45, "45s"}, {600, "10m"}, {3600, "1h"},
	} {
		calls := 0
		client := func(request *http.Request) (*http.Response, error) {
			calls++
			body := fmt.Sprintf(`{"kind":"rate_limited","retry_after":%d}`, test.seconds)
			return reply(http.StatusTooManyRequests, body)(request)
		}
		got := runAccount(t, nil, client, "email", "new@example.test")
		if calls != 1 || !strings.Contains(got, test.hint) || strings.Count(got, "Try again") != 1 || strings.Contains(got, "automatically") {
			t.Fatalf("wait %ds: requests=%d message=%s", test.seconds, calls, got)
		}
	}
}

func TestStatusRendersScheduledRetry(t *testing.T) {
	status := account.Snapshot{
		State: account.Unavailable, Recovery: account.WaitForRetry, RetryAt: time.Now().Add(time.Minute),
		Failure: account.DescribeFailure(account.HTTPStatusError(http.StatusServiceUnavailable)),
	}
	if got := Describe(status); !strings.Contains(got, "503") || !strings.Contains(got, "automatically") || !strings.Contains(got, status.RetryAt.Local().Format(time.TimeOnly)) || strings.Contains(got, "Try again") {
		t.Fatalf("conflicting recovery instructions: %s", got)
	}
}

func TestDeliveredEmailPointsStraightToVerification(t *testing.T) {
	now := time.Unix(100, 0)
	calls := 0
	client := accountClient(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.URL.Path != "/v1/accounts/email" {
			t.Fatalf("unexpected request to %s", request.URL.Path)
		}
		return reply(http.StatusOK, `{"mode":"email","id":"sent","delivery_revision":1,"expires_at":160}`)(request)
	})
	service, err := account.New(account.Config{URL: "https://account.invalid", Root: [32]byte{1}, Store: &account.MemoryStore{}, Client: client, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	out := &lines{}
	runner := Runner{Service: service, Output: out}
	for _, args := range [][]string{{"email", "alice@example.test"}, {"status"}, {"refresh"}} {
		out.Reset()
		runner.Run(t.Context(), args)
		if calls != 1 || !strings.Contains(out.String(), "wind account verify") || strings.Contains(out.String(), "wind account email") {
			t.Fatalf("%v: requests=%d, feedback=%s", args, calls, out)
		}
	}
	now = now.Add(time.Minute)
	out.Reset()
	runner.Run(t.Context(), []string{"status"})
	if calls != 1 || !strings.Contains(out.String(), "wind account email") || strings.Contains(out.String(), "wind account verify") {
		t.Fatalf("expired code: requests=%d, feedback=%s", calls, out)
	}
}

func TestUnsavedLoginExplainsWhichAccountNewSharesUse(t *testing.T) {
	data, err := os.ReadFile("../../../../testdata/network/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Now     int64
		Root    string
		Session json.RawMessage
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	root, err := serviceauthority.PublicKey(vector.Root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := account.Config{URL: "https://account.invalid", Root: root, Store: failedUpdate{savedAccount(t), syscall.ENOSPC}, Client: reply(http.StatusOK, string(vector.Session)), Now: func() time.Time { return time.Unix(vector.Now, 0) }}
	service, err := account.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	before, _ := service.Snapshot()
	out := &lines{}
	runner := Runner{Service: service, Output: out, Input: strings.NewReader("test-password\n")}
	if code := runner.Run(t.Context(), []string{"login", "alice", "--password-stdin"}); code != command.ExitFailure {
		t.Fatalf("login exit=%d", code)
	}
	message := out.String()
	if before.Account == "" || !strings.Contains(message, "Sign-in did not finish.") ||
		!strings.Contains(message, before.Account) || !strings.Contains(message, loginCommand) ||
		strings.Contains(message, "test-password") {
		t.Fatalf("missing account or recovery command: %s", message)
	}
	if got := unsavedLoginMessage(account.Snapshot{Selection: account.SignedOut}); !strings.Contains(got, "signed out") {
		t.Fatalf("signed-out unsaved login message: %s", got)
	}
	if got := unsavedLoginMessage(account.Snapshot{Selection: account.Selected, State: account.Denied, Account: "acc-denied"}); !strings.Contains(got, "acc-denied") || strings.Contains(got, "New shares") {
		t.Fatalf("selected-only unsaved login message: %s", got)
	}
	if got := unsavedLoginMessage(account.Snapshot{Selection: account.SelectionUnknown}); !strings.Contains(got, "could not be confirmed") {
		t.Fatalf("unknown unsaved login message: %s", got)
	}
}

func TestResumeIssuedAccountFromANewInvocation(t *testing.T) {
	data, err := os.ReadFile("../../../../testdata/network/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Now     int64
		Root    string
		Session json.RawMessage
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	root, err := serviceauthority.PublicKey(vector.Root)
	if err != nil {
		t.Fatal(err)
	}
	var issued struct {
		Secret string `json:"credential_secret"`
	}
	if err := json.Unmarshal(vector.Session, &issued); err != nil {
		t.Fatal(err)
	}
	store := &account.MemoryStore{}
	if _, err := store.Update(t.Context(), func(account.Record) (account.Record, error) {
		return account.Record{SetupSecret: issued.Secret, Registration: &account.RegistrationStep{Challenge: account.Challenge{
			Mode: "email", DeliveryRevision: 1, ID: "delivered", ExpiresAt: uint64(vector.Now) + 60,
		}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	run := func(storage account.Store, path string, want command.ExitCode, args ...string) string {
		t.Helper()
		calls := 0
		client := accountClient(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.URL.Path != path {
				t.Fatalf("unexpected request to %s", req.URL.Path)
			}
			return reply(http.StatusOK, string(vector.Session))(req)
		})
		service, err := account.New(account.Config{URL: "https://account.invalid", Root: root, Store: storage, Client: client, Now: func() time.Time { return time.Unix(vector.Now, 0) }})
		if err != nil {
			t.Fatal(err)
		}
		defer service.Close()
		out := &lines{}
		if code := (Runner{Service: service, Output: out}).Run(t.Context(), args); code != want || calls != 1 || strings.Contains(out.String(), issued.Secret) {
			t.Fatalf("unexpected result for %s: code=%d calls=%d", args[0], code, calls)
		}
		return out.String()
	}
	got := run(failedUpdate{store, syscall.ENOSPC}, "/v1/accounts", command.ExitFailure, "verify", "code")
	if !strings.Contains(got, "wind account resume") || strings.Contains(got, "wind account email") {
		t.Fatal("missing recovery command after successful verification")
	}
	run(store, "/v1/accounts/ticket", command.ExitOK, "resume")
	if record, err := store.Load(t.Context()); err != nil || record.Credential == nil || record.Registration != nil {
		t.Fatal("resume did not persist the issued account")
	}
}

func TestBlockedAccessAdviceFollowsTheAffectedIdentity(t *testing.T) {
	denied := reply(http.StatusForbidden, `{"kind":"denied","reason":"account_blocked"}`)
	selected := savedAccount(t)
	got := runAccount(t, selected, denied, "login", "another", "--password-stdin")
	if !strings.Contains(got, "blocked") || strings.Contains(got, "account refresh") {
		t.Fatalf("login target inherited the selected device action: %s", got)
	}
	if record, err := selected.Load(t.Context()); err != nil || record.Denial != "" || record.Credential == nil {
		t.Fatalf("login refusal affected the active device: %v", err)
	}
	if got := runAccount(t, selected, denied, "refresh"); !strings.Contains(got, "account refresh") {
		t.Fatalf("missing device recovery: %s", got)
	}
	setup := &account.MemoryStore{}
	for _, op := range []string{"register", "status", "resume"} {
		got := runAccount(t, setup, denied, op)
		if !strings.Contains(got, "blocked") || !strings.Contains(got, "account resume") {
			t.Fatalf("%s lost the refusal or its lookup: %s", op, got)
		}
	}
}

func TestNamedAccountRecoveryAfterRevocation(t *testing.T) {
	store := savedAccount(t)
	if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
		record.Credential.Username = "alice"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	got := runAccount(t, store, reply(http.StatusForbidden, `{"kind":"denied","reason":"credential_revoked"}`), "refresh")
	if !strings.Contains(got, "wind account login") || strings.Contains(got, "--relay") {
		t.Fatalf("named account recovery: %s", got)
	}
}

type failOnWrite struct {
	account.Store
	after int
	err   error
}

func (store *failOnWrite) Update(ctx context.Context, apply func(account.Record) (account.Record, error)) (account.Record, error) {
	if store.after == 0 {
		return account.Record{}, store.err
	}
	store.after--
	return store.Store.Update(ctx, apply)
}

func TestUnsavedEmailDeliveryRequestsANewCode(t *testing.T) {
	now := time.Unix(100, 0)
	store := &failOnWrite{Store: &account.MemoryStore{}, after: 1, err: syscall.ENOSPC}
	client := reply(http.StatusOK, `{"mode":"email","id":"sent","delivery_revision":1,"expires_at":160}`)
	service, err := account.New(account.Config{URL: "https://account.invalid", Root: [32]byte{1}, Store: store, Client: client, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	out := &lines{}
	runner := Runner{Service: service, Output: out}
	if code := runner.Run(t.Context(), []string{"email", "alice@example.test"}); code != command.ExitFailure {
		t.Fatalf("email exit = %d, want failure", code)
	}
	got := out.String()
	if !strings.Contains(got, "sent the verification email") || !strings.Contains(got, "disk space") || !strings.Contains(got, "wind account email") || strings.Contains(got, "wind account verify") {
		t.Fatalf("unsaved delivery message: %s", got)
	}

	// A later invocation can see only the setup, even after storage recovers.
	noSubmission := func(*http.Request) (*http.Response, error) {
		t.Fatal("a new invocation submitted the previous command's code")
		return nil, nil
	}
	if retry := runAccount(t, store.Store, noSubmission, "verify", "123456"); !strings.Contains(retry, "wind account email") {
		t.Fatalf("missing resend guidance in the next invocation: %s", retry)
	}
}
