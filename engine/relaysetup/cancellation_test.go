package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/relayconfig"
)

func setupFile(t *testing.T, pending *installationRecord) FileStore {
	t.Helper()
	store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
	if err := store.Settings.Replace(prior().Config); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(t.Context(), func(s *Snapshot) error { s.seedInstallation(pending); return nil }); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestRevocationSurvivesRestartAndCoexistsWithAnotherApproval(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pending := pendingCredential(now).onlyInstallation()
	store := setupFile(t, pending)
	offline := true
	calls := 0
	deps := Dependencies{Store: store, Now: func() time.Time { return now }, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "other.example" && req.URL.Path == "/.well-known/windshare" {
			return nil, errors.New("offline")
		}
		if req.URL.Path != "/api/enrollments/cancel" || req.URL.Host != "private.example" {
			t.Fatal(req.URL)
		}
		var body map[string]string
		if json.NewDecoder(req.Body).Decode(&body) != nil || body["claim_secret"] != pending.ClaimSecret || body["enrollment_id"] != pending.EnrollmentID {
			t.Fatal("lost claimant during revocation")
		}
		calls++
		if offline {
			return nil, errors.New("offline")
		}
		return response(http.StatusOK, struct{}{})
	})}
	if err := New(deps).Cancel(t.Context(), pending.RelayURL); !errors.Is(err, ErrRevocationPending) {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(store.Settings.Path+".state", recordName(pending.OperationID)))
	if err != nil || strings.Contains(string(raw), pending.Credential.AccessKey) || strings.Contains(string(raw), "user_code") {
		t.Fatalf("revocation retained installable state: %v", err)
	}
	now = now.Add(24 * time.Hour)
	if _, err := New(deps).Run(t.Context(), Request{Operation: AddProfile, URL: "https://other.example", AccessKey: "manual-key"}, nil); err != nil || calls != 1 {
		t.Fatalf("unrelated key import retried or blocked on old relay: requests=%d error=%v", calls, err)
	}
	other := pendingCredential(now).onlyInstallation()
	other.OperationID, other.RelayURL = "second", "https://third.example"
	other.ApprovedConsoleOrigin = other.ConsoleURL
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		if s.onlyInstallation() != nil || len(s.revocations) != 1 {
			t.Fatal("revocation lost or still reserving setup")
		}
		s.seedInstallation(other)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	offline = false
	if err := New(deps).Cleanup(t.Context(), pending.RelayURL); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.revocations) != 0 || calls != 2 || saved.onlyInstallation() == nil || saved.onlyInstallation().OperationID != other.OperationID || len(saved.Profiles) != 2 {
		t.Fatalf("retry affected a different operation: %v", err)
	}
}

type unwritableSetupStore struct {
	*memoryStore
	failure error
}

func (store unwritableSetupStore) Update(context.Context, func(*Snapshot) error) (Snapshot, error) {
	return Snapshot{}, store.failure
}

func TestFailedLocalAbandonmentDoesNotSendCancellation(t *testing.T) {
	failure := errors.New("disk unavailable")
	store := unwritableSetupStore{memoryStore: &memoryStore{saved: pendingCredential(time.Now())}, failure: failure}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
		t.Fatal("revocation sent before the local commit")
		return nil, nil
	})})
	if err := service.Cancel(t.Context(), store.saved.onlyInstallation().RelayURL); !errors.Is(err, failure) || !errors.Is(err, ErrCancellationUnconfirmed) || errors.Is(err, ErrRevocationPending) || store.saved.onlyInstallation() == nil {
		t.Fatalf("local persistence failure reported as deferrable: %v", err)
	}
}

func TestCancelDuringActivationCannotResumeAndNextKeyImportCleansUp(t *testing.T) {
	pending := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, pending)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	activations, cancellations := 0, 0
	deps := Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/enrollments/installed":
			activations++
			cancel(task.ErrUserCancelled)
			return nil, req.Context().Err()
		case "/api/enrollments/cancel":
			cancellations++
			if req.Context().Err() != nil {
				t.Fatal("cleanup reused the cancelled context")
			}
			if cancellations == 1 {
				return nil, errors.New("console offline")
			}
			return response(http.StatusOK, struct{}{})
		case "/.well-known/windshare":
			return nil, errors.New("no discovery")
		default:
			t.Fatal(req.URL)
			return nil, nil
		}
	})}
	request := Request{Operation: AddProfile, URL: pending.RelayURL}
	_, err := New(deps).Run(ctx, request, nil)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrRevocationPending) {
		t.Fatalf("cancellation lost the remote outcome: %v", err)
	}
	saved, err := store.Load()
	if err != nil || saved.onlyInstallation() != nil || len(saved.revocations) != 1 || len(saved.Profiles) != 1 {
		t.Fatal("cancelled installation can still publish a key", err)
	}
	request.AccessKey = "manual-key"
	if _, err := New(deps).Run(t.Context(), request, nil); err != nil {
		t.Fatal(err)
	}
	saved, err = store.Load()
	if err != nil || activations != 1 || cancellations != 2 || len(saved.revocations) != 0 || len(saved.Profiles) != 2 || saved.Profiles[1].AccessKey != request.AccessKey {
		t.Fatalf("manual import did not settle the old credential: attempts=%d cancellations=%d err=%v", activations, cancellations, err)
	}
}

func TestCancelTargetCannotFollowAResumeOrReplacement(t *testing.T) {
	store := &memoryStore{saved: pendingCredential(time.Now())}
	original := store.saved.onlyInstallation()
	offer := original.options(original.RelayRevision)
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
		t.Fatal("stale cancellation reached the console")
		return nil, nil
	})})
	resumed, replaced := *original, *original
	resumed.Generation++
	replaced.OperationID = "replacement"
	for _, current := range []*installationRecord{&resumed, &replaced, nil} {
		store.saved.seedInstallation(current)
		if err := service.Cancel(t.Context(), offer.CancelTarget()); !errors.Is(err, ErrSetupSuperseded) {
			t.Fatalf("expected stale attempt rejection, got %v", err)
		}
		if store.saved.onlyInstallation() != current || len(store.saved.revocations) != 0 {
			t.Fatal("stale cancellation changed saved state")
		}
	}
}

func TestRevocationRetryTargetIsIndependentOfOtherGrantsAtSameAddress(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	calls := 0
	deps := Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["enrollment_id"] != p.EnrollmentID {
			t.Fatal("retry touched an unrelated grant")
		}
		calls++
		if calls == 1 {
			return nil, errors.New("offline")
		}
		return response(http.StatusOK, struct{}{})
	})}
	err := New(deps).Cancel(t.Context(), p.RelayURL)
	failure, ok := errors.AsType[*PendingRevocation](err)
	if !ok || !errors.Is(err, ErrRevocationPending) {
		t.Fatal("missing targeted retry", err)
	}
	other := *p
	other.OperationID, other.EnrollmentID, other.Credential.AccessKey = "second", "other", "another-key"
	queueRevocation(t, store, &other)
	for range 2 {
		if err := New(deps).Cleanup(t.Context(), failure.RetryTarget); err != nil || calls != 2 {
			t.Fatalf("retry: calls=%d err=%v", calls, err)
		}
	}
	after, err := store.Load()
	if err != nil || len(after.revocations) != 1 || after.revocations[other.OperationID].EnrollmentID != other.EnrollmentID {
		t.Fatal("retry changed a different receipt", err)
	}
}
