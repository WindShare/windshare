package relaysetup

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

func setupFile(t *testing.T, pending *PendingSetup) FileStore {
	t.Helper()
	store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
	if err := store.Settings.Save(prior().Config); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(t.Context(), func(s *Snapshot) error { s.seedPairing(pending); return nil }); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestOfflineApprovalDoesNotReserveOtherRelays(t *testing.T) {
	const other = "https://other.example"
	for _, scenario := range []string{"cancelled", "cancelled yesterday", "expired interruption", "expired cancellation", "expired same relay key"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			pending := expiredPending(now)
			expiry := now.Add(time.Minute)
			setExpiry(pending, expiry.UnixMilli())
			store := setupFile(t, pending)
			cancels := 0
			deps := Dependencies{Store: store, Now: func() time.Time { return now }, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/enrollments/cancel" {
					cancels++
				} else if req.URL.Path != "/.well-known/windshare" {
					t.Fatalf("unexpected %s", req.URL)
				}
				return nil, errors.New("offline")
			})}
			if scenario == "cancelled" || scenario == "cancelled yesterday" {
				if err := New(deps).Cancel(t.Context(), pending.RelayURL); err != nil || cancels != 1 {
					t.Fatalf("cancel = %v, requests = %d", err, cancels)
				}
			} else {
				now = expiry
				if scenario == "expired cancellation" {
					if err := New(deps).Cancel(t.Context(), pending.RelayURL); err != nil || cancels != 0 {
						t.Fatalf("expired cancellation contacted relay: %v", err)
					}
				}
			}
			if scenario == "cancelled yesterday" {
				now = now.Add(24 * time.Hour)
			}
			target := other
			if scenario == "expired same relay key" {
				target = pending.RelayURL
			}
			_, err := New(deps).Run(t.Context(), Request{URL: target, Operation: AddProfile, AccessKey: "manual-key"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := store.Load()
			if err != nil || saved.onlyPairing() != nil || len(saved.revocations) != 0 || len(saved.Profiles) != 2 ||
				saved.Profiles[1].AccessKey != "manual-key" || saved.Profiles[1].PublicURL != target || saved.FrontURL != prior().FrontURL {
				t.Fatalf("offline key import did not persist independently: %v", err)
			}
		})
	}
}

func TestRevocationSurvivesRestartAndCoexistsWithAnotherApproval(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pending := pendingCredential(now).onlyPairing()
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
		if json.NewDecoder(req.Body).Decode(&body) != nil || body["claim_secret"] != pending.ClaimSecret || body["enrollment_id"] != pending.enrollment().ID {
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
	if err != nil || strings.Contains(string(raw), pending.credential().AccessKey) || strings.Contains(string(raw), "user_code") {
		t.Fatalf("revocation retained installable state: %v", err)
	}
	now = now.Add(24 * time.Hour)
	if _, err := New(deps).Run(t.Context(), Request{Operation: AddProfile, URL: "https://other.example", AccessKey: "manual-key"}, nil); err != nil || calls != 1 {
		t.Fatalf("unrelated key import retried or blocked on old relay: requests=%d error=%v", calls, err)
	}
	other := expiredPending(now)
	other.OperationID, other.RelayURL = "second", "https://third.example"
	other.ApprovedConsoleOrigin = other.ConsoleURL
	setExpiry(other, now.Add(time.Minute).UnixMilli())
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		if s.onlyPairing() != nil || len(s.revocations) != 1 {
			t.Fatal("revocation lost or still reserving setup")
		}
		s.seedPairing(other)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	offline = false
	if err := New(deps).Cancel(t.Context(), pending.RelayURL); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.revocations) != 0 || calls != 2 || saved.onlyPairing() == nil || saved.onlyPairing().OperationID != other.OperationID || len(saved.Profiles) != 2 {
		t.Fatalf("retry affected a different operation: %v", err)
	}
}

func TestCancellationUsesLockedPhaseAndExactReceipt(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	saved := pendingCredential(now)
	store := &memoryStore{saved: saved}
	service := New(Dependencies{Store: store, Now: func() time.Time { return now }, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("offline")
	})})
	// The caller observed an approval, but another process checkpointed the
	// claim before cancellation acquired the write lock.
	stale := saved.onlyPairing().withPhase(awaiting{Enrollment: saved.onlyPairing().enrollment()})
	if err := service.cancelPending(t.Context(), stale); !errors.Is(err, ErrRevocationPending) || len(store.saved.revocations) != 1 {
		t.Fatalf("stale phase lost the revocation: %v", err)
	}
	service.dependencies.Network.client = fakeHTTP(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, struct{}{})
	})
	if err := service.StopOperation(t.Context(), stale.OperationID, AbandonPairing); err != nil {
		t.Fatal(err)
	}
	replacement := expiredPending(now)
	replacement.OperationID = "replacement"
	store.saved.seedPairing(replacement)
	if err := service.StopOperation(t.Context(), stale.OperationID, AbandonPairing); !errors.Is(err, ErrNoPendingSetup) || store.saved.onlyPairing() == nil {
		t.Fatalf("stale cancellation touched a new setup at the same URL: %v", err)
	}
}

func TestFailedLocalAbandonmentDoesNotSendCancellation(t *testing.T) {
	failure := errors.New("disk unavailable")
	store := uncertainSetupStore{memoryStore: &memoryStore{saved: pendingCredential(time.Now())}, failure: failure}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
		t.Fatal("revocation sent before the local commit")
		return nil, nil
	})})
	if err := service.Cancel(t.Context(), store.saved.onlyPairing().RelayURL); !errors.Is(err, failure) || errors.Is(err, ErrRevocationPending) || store.saved.onlyPairing() == nil {
		t.Fatalf("local persistence failure reported as deferrable: %v", err)
	}
}
