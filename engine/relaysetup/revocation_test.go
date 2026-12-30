package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

func queueRevocation(t *testing.T, store FileStore, pending *installationRecord) {
	t.Helper()
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		s.trackInstallation(pending)
		return s.retire(pending)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRevocationWaitsForPendingMountDecision(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	p.RelayURL = "https://private.example/%C3%A9/x"
	store := setupFile(t, p)
	queueRevocation(t, store, p)
	c, err := relayconfig.Decode(strings.NewReader(`{"profiles":[{"url":"https://private.example/é%2Fx","access_key":"claimed-key"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Settings.Replace(c); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	work, ok := saved.revocations[p.OperationID]
	if !ok {
		t.Fatal("revocation receipt lost")
	}
	service := New(Dependencies{Store: store})
	calls := 0
	notify := func(_ context.Context, w revocation) error {
		calls++
		if w.RelayURL != p.RelayURL {
			t.Fatal("revocation changed target")
		}
		return nil
	}
	if err := service.revoke(t.Context(), work, notify); !errors.Is(err, ErrRevocationPending) || calls != 0 {
		t.Fatal("revoked an unresolved credential", err)
	}
	if _, err := store.Update(t.Context(), func(s *Snapshot) error { return s.RemoveRelay(s.MountRepairs()[0].Reference) }); err != nil {
		t.Fatal(err)
	}
	if err := service.revoke(t.Context(), work, notify); err != nil || calls != 1 {
		t.Fatal("revocation did not resume after removal", err)
	}
}

func TestRevocationRechecksOwnershipAfterDiscovery(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	queueRevocation(t, store, p)
	imported := prior().Config
	imported.Profiles = append(imported.Profiles, p.profile(p.Credential))
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("contacted the console after another client adopted the credential", r.URL)
		}
		if err := store.Settings.Replace(imported); err != nil {
			t.Fatal(err)
		}
		return response(200, discovery{Version: 1, RelayURL: p.RelayURL, ConsoleURL: p.RelayURL, Access: "restricted"})
	})})
	_, err := service.Run(t.Context(), Request{URL: p.RelayURL, DeviceName: "test", Operation: AddProfile}, nil)
	if !errors.Is(err, ErrSettingsChanged) {
		t.Fatal(err)
	}
	after, err := store.Load()
	if err != nil || len(after.revocations) != 0 || after.SettingsRevision() != imported.SettingsRevision() {
		t.Fatal("import did not take over the credential", err)
	}
}

func TestRevocationOnlyBlocksConflictingImportsDuringRequest(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	imported := prior().Config
	imported.Profiles = append(imported.Profiles, p.profile(p.Credential))
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/enrollments/cancel" {
			t.Fatal(r.URL)
		}
		if err := store.Settings.Replace(imported); !errors.Is(err, relayconfig.ErrCredentialRevoking) {
			t.Fatalf("concurrent adoption allowed: %v", err)
		}
		_, err := store.Update(t.Context(), func(s *Snapshot) error {
			s.Config = imported
			return nil
		})
		if !errors.Is(err, relayconfig.ErrCredentialRevoking) {
			t.Fatalf("concurrent setup bypassed revocation: %v", err)
		}
		if err := store.Settings.Replace(prior().Config); err != nil {
			t.Fatal("unrelated import blocked during cancellation", err)
		}
		return response(http.StatusServiceUnavailable, struct{}{})
	})})
	if err := service.Cancel(t.Context(), p.RelayURL); !errors.Is(err, ErrRevocationPending) {
		t.Fatal(err)
	}
	if err := store.Settings.Replace(imported); err != nil {
		t.Fatal("lease outlived request", err)
	}
	if err := service.Cleanup(t.Context(), p.RelayURL); err != nil {
		t.Fatal("imported credential was revoked", err)
	}
}

func TestPostCommitCleanupCannotAdoptLaterRevocations(t *testing.T) {
	first := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, first)
	queueRevocation(t, store, first)
	var worker RevocationWork
	calls := 0
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/.well-known/windshare" {
			return nil, errors.New("offline")
		}
		var body map[string]string
		if r.URL.Path != "/api/enrollments/cancel" || json.NewDecoder(r.Body).Decode(&body) != nil || body["enrollment_id"] != first.EnrollmentID {
			t.Fatal("post-commit cleanup reached another grant")
		}
		calls++
		return response(http.StatusOK, struct{}{})
	})})
	result, err := service.Commit(t.Context(), Request{
		URL: first.RelayURL, Operation: AddProfile, AccessKey: "manual-key",
		StartRevocations: func(work RevocationWork) { worker = work },
	}, nil)
	if err != nil || result.Revocations != RevocationRunning || worker == nil || calls != 0 {
		t.Fatal("save did not hand off cleanup", err)
	}
	later := *first
	later.OperationID, later.EnrollmentID, later.Credential.AccessKey = "later", "second-device", "second-key"
	queueRevocation(t, store, &later)
	if worker(t.Context()) != RevocationClear || calls != 1 {
		t.Fatal("failed to settle the original grant")
	}
	after, err := store.Load()
	if err != nil || len(after.revocations) != 1 || after.revocations[later.OperationID].EnrollmentID != later.EnrollmentID {
		t.Fatal("post-commit cleanup consumed another grant", err)
	}
}

func TestCleanupAttemptsEveryReceiptWithoutAbandoningNewInstallation(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	for _, id := range []string{"first", "second"} {
		previous := *p
		previous.OperationID, previous.EnrollmentID = id, id
		previous.Credential.AccessKey = "key-" + id
		queueRevocation(t, store, &previous)
	}
	calls := map[string]int{}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		id := body["enrollment_id"]
		if id != "first" && id != "second" {
			t.Fatal("cancelled newer installation")
		}
		calls[id]++
		if id == "first" && calls[id] == 1 {
			return response(503, struct{}{})
		}
		return response(200, struct{}{})
	})})
	if err := service.Cleanup(t.Context(), p.RelayURL); !errors.Is(err, ErrRevocationPending) || len(calls) != 2 {
		t.Fatalf("partial cleanup calls=%v err=%v", calls, err)
	}
	if err := service.Cleanup(t.Context(), p.RelayURL); err != nil {
		t.Fatal(err)
	}
	after, err := store.Load()
	if err != nil || !p.owns(after.installationFor(p.RelayURL)) || len(after.revocations) != 0 || calls["first"] != 2 || calls["second"] != 1 {
		t.Fatalf("cleanup calls=%v err=%v", calls, err)
	}
}
