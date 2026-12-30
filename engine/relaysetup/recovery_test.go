package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

func approvalFixture(now time.Time) *browserPairing {
	return &browserPairing{
		OperationID: "operation", RelayURL: "https://private.example", ConsoleURL: "https://private.example", ClaimSecret: encode(make([]byte, claimSecretBytes)),
		RelayRevision: prior().relayRevision("https://private.example"),
		DeviceName:    "Laptop", Enrollment: enrollment{ID: "enrollment", UserCode: "ABCD-EFGH", VerificationURL: "https://private.example/", IntervalMS: 5000, ExpiresAt: now.Add(time.Minute).UnixMilli()},
	}
}

func TestCancellationOfClaimedCredentialDoesNotInstallIt(t *testing.T) {
	now := time.Unix(100, 0)
	saved := pendingCredential(now)
	store := &memoryStore{saved: saved}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/enrollments/cancel" {
			t.Fatal(req.URL)
		}
		return response(200, map[string]bool{"ok": true})
	})})
	if err := service.Cancel(t.Context(), saved.onlyInstallation().RelayURL); err != nil {
		t.Fatal(err)
	}
	if store.saved.onlyInstallation() != nil || len(store.saved.Profiles) != 1 {
		t.Fatal("cancellation installed credential")
	}
}

func TestClaimedInstallationResumesAfterProcessExit(t *testing.T) {
	const (
		childConfig       = "WINDSHARE_TEST_INSTALLATION_EXIT_CONFIG"
		exitDuringInstall = 37
		childTimeout      = 15 * time.Second
	)
	request := Request{URL: "https://relay.example", DeviceName: "Laptop", Operation: AddProfile}
	issued := credentialResponse{ID: "device", AccessKey: "claimed-key"}
	if path := os.Getenv(childConfig); path != "" {
		store := FileStore{Settings: relayconfig.FileStore{Path: path}}
		network := fakeNetwork(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/.well-known/windshare":
				return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: request.URL, ConsoleURL: request.URL})
			case "/api/enrollments":
				return enrollmentReply(request.URL, time.Now())
			case "/api/enrollments/claim":
				entries, err := os.ReadDir(filepath.Join(path+".state", "setup"))
				if len(entries) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("browser approval wrote a setup record before claim: %v", err)
				}
				return response(http.StatusOK, issued)
			case "/api/enrollments/installed":
				// Returning an error would let deferred cleanup change the state a restart sees.
				os.Exit(exitDuringInstall)
			}
			t.Fatal("unexpected request during pairing", r.URL)
			return nil, nil
		})
		_, err := New(Dependencies{Store: store, Network: network}).Run(t.Context(), request, nil)
		t.Fatal("pairing returned before the simulated crash", err)
	}

	store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
	ctx, cancel := context.WithTimeout(t.Context(), childTimeout)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
	child.Env = append(os.Environ(), childConfig+"="+store.Settings.Path)
	output, err := child.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != exitDuringInstall {
		t.Fatalf("expected exit during installation, got %v\n%s", err, output)
	}

	before, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	pending := before.installationFor(request.URL)
	if len(before.Profiles) != 0 || pending == nil || pending.Credential.ID != issued.ID {
		t.Fatal("interrupted installation must retain the claimed credential without publishing it")
	}
	raw, err := os.ReadFile(filepath.Join(store.Settings.Path+".state", recordName(pending.OperationID)))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"user_code", "verification_uri", "verification_url", "device_name", "account_invitation", "account_login_page", "expires_at"} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("browser field %s persisted after claim", field)
		}
	}
	restarted := New(Dependencies{Store: store})
	view, err := restarted.Recovery()
	if err != nil || len(view.Relays) != 1 || view.Relays[0].RelayURL != request.URL ||
		view.Relays[0].Installation == nil || view.Relays[0].Installation.Options != CanResume {
		t.Fatal("a first installation must be discoverable after process exit", err)
	}
	request.Installation = InstallationDecision{Action: ResumeInstallation, Attempt: view.Relays[0].Installation.Attempt}
	confirmations := 0
	network := fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != request.URL+"/api/enrollments/installed" {
			t.Fatal("resume repeated an earlier pairing step", r.Method, r.URL)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["enrollment_id"] != pending.EnrollmentID || body["claim_secret"] != pending.ClaimSecret {
			t.Fatal("confirmation did not use the saved enrollment")
		}
		confirmations++
		return response(http.StatusOK, struct{}{})
	})
	result, err := New(Dependencies{Store: store, Network: network}).Run(t.Context(), request, nil)
	if err != nil || confirmations != 1 || result.CredentialID != issued.ID {
		t.Fatalf("resume: confirmations=%d credential=%q err=%v", confirmations, result.CredentialID, err)
	}
	after, err := store.Load()
	if err != nil || after.installationFor(request.URL) != nil || len(after.Profiles) != 1 || after.Profiles[0].AccessKey != issued.AccessKey {
		t.Fatal("resume did not commit the claimed key and retire the pending installation", err)
	}
}

func TestRecoveryOffersFollowRelayEditsAndImports(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	service := New(Dependencies{Store: store})
	option := func(expected InstallationOptions) InstallationOffer {
		t.Helper()
		view, err := service.Recovery()
		if err != nil || len(view.Relays) != 1 || view.Relays[0].Installation == nil || view.Relays[0].Installation.Options != expected {
			t.Fatalf("expected %s: %v %v", expected, view, err)
		}
		return *view.Relays[0].Installation
	}
	original := option(CanResume)
	settings, err := store.Settings.Update(t.Context(), func(c *relayconfig.Config) error {
		c.Profiles = append(c.Profiles, p.profile(credential{AccessKey: "concurrent-edit"}))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	changed := option(CanReplace)
	if original.Attempt == changed.Attempt {
		t.Fatal("old consent survived a concurrent edit")
	}
	if err := store.Settings.Replace(settings); err != nil {
		t.Fatal(err)
	}
	withdrawn := option(CanOnlyAbandon)
	state, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []InstallationAction{ResumeInstallation, RestartInstallation, ReplaceInstallation, AbandonInstallation} {
		req := Request{URL: p.RelayURL, Installation: InstallationDecision{Action: action, Attempt: withdrawn.Attempt}}
		_, err := req.plan(state)
		if (err == nil) != (action == AbandonInstallation) {
			t.Fatalf("wrong import permissions for %s: %v", action, err)
		}
	}
}

func TestRecoverySeparatesRevocationsAndMalformedFiles(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	previous := *p
	previous.OperationID, previous.EnrollmentID = "previous", "old-device"
	previous.Credential.AccessKey = "old-manual-key"
	previous.RelayURL = "wss://PRIVATE.example:443/"
	queueRevocation(t, store, &previous)
	bad := "setup/unreadable.json"
	if err := os.WriteFile(filepath.Join(store.Settings.Path+".state", bad), []byte("broken-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		var body map[string]string
		if r.URL.Path != "/api/enrollments/cancel" || json.NewDecoder(r.Body).Decode(&body) != nil || body["enrollment_id"] != previous.EnrollmentID {
			t.Fatal("contacted a different enrollment")
		}
		calls++
		return response(200, struct{}{})
	})})
	before, err := service.Recovery()
	if err != nil || calls != 0 || len(before.Relays) != 1 || len(before.Relays[0].Revocations) != 1 ||
		before.Relays[0].Installation == nil || len(before.DamagedRecords) != 1 || before.DamagedRecords[0] != bad {
		t.Fatalf("unexpected pending work: %+v %v", before, err)
	}
	data, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{p.ClaimSecret, p.Credential.AccessKey, previous.Credential.AccessKey, previous.EnrollmentID, "broken-secret", p.RelayRevision.Profile} {
		if private != "" && strings.Contains(string(data), private) {
			t.Fatal("private setup state escaped the engine")
		}
	}
	if err := service.RetryRevocations(t.Context(), before.Relays[0].Revocations); err != nil {
		t.Fatal(err)
	}
	after, err := service.Recovery()
	if err != nil || calls != 1 || len(after.Relays) != 1 || len(after.Relays[0].Revocations) != 0 || after.Relays[0].Installation == nil ||
		*after.Relays[0].Installation != *before.Relays[0].Installation || len(after.DamagedRecords) != 1 {
		t.Fatal("retry altered unrelated work", err)
	}
}

func TestRecoveryRetriesOnlyDisplayedRevocations(t *testing.T) {
	pending := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, pending)
	retire := func(id string) {
		t.Helper()
		old := *pending
		old.OperationID, old.EnrollmentID, old.Credential.AccessKey = id, "grant-"+id, "key-"+id
		queueRevocation(t, store, &old)
	}
	var calls []string
	deps := Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		var body map[string]string
		if r.URL.Path != "/api/enrollments/cancel" || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Fatal(r.URL)
		}
		calls = append(calls, body["enrollment_id"])
		return response(http.StatusOK, struct{}{})
	})}
	desktop, cli := New(deps), New(deps)
	displayed := func() []RevocationRef {
		t.Helper()
		view, err := desktop.Recovery()
		if err != nil || len(view.Relays) != 1 || view.Relays[0].Installation == nil {
			t.Fatal("lost current installation", err)
		}
		return view.Relays[0].Revocations
	}

	retire("first")
	stale := displayed()
	if len(stale) != 1 || cli.Cleanup(t.Context(), string(stale[0])) != nil {
		t.Fatal("could not settle the original grant from another client")
	}
	retire("second")
	if err := desktop.RetryRevocations(t.Context(), stale); err != nil || !slices.Equal(calls, []string{"grant-first"}) {
		t.Fatalf("a stale retry reached a later grant: %v %v", calls, err)
	}

	retire("third")
	batch := displayed()
	if len(batch) != 2 || !slices.Equal(batch, displayed()) {
		t.Fatal("unstable recovery batch", batch)
	}
	retire("fourth")
	for _, invalid := range [][]RevocationRef{nil, {batch[0], "revoke-?"}, {RevocationRef(pending.RelayURL)}} {
		if err := desktop.RetryRevocations(t.Context(), invalid); err == nil || len(calls) != 1 {
			t.Fatal("invalid selection reached a console", calls, err)
		}
	}
	for range 2 {
		if err := desktop.RetryRevocations(t.Context(), append(slices.Clone(batch), batch[0])); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(calls)
	if !slices.Equal(calls, []string{"grant-first", "grant-second", "grant-third"}) || len(displayed()) != 1 {
		t.Fatal("retry did not isolate the displayed grants", calls)
	}
}
