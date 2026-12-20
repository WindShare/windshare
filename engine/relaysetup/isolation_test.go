package relaysetup

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/internal/statefile"
)

func writeSetupRecord(t *testing.T, store FileStore, id string, data []byte) string {
	t.Helper()
	path := filepath.Join(statefile.StateDirectory(store.Settings.Path), recordName(id))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, data) {
			t.Error("isolated record was changed or removed", path, err)
		}
	})
	return path
}

func TestIsolatedRecordsDoNotBlockAnotherRelay(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pending := pendingCredential(now).onlyPairing()
	for _, scenario := range []struct {
		name  string
		guest bool
		key   string
		pair  bool
	}{
		{name: "offline key", key: "manual-key"},
		{name: "guest", guest: true},
		{name: "open"},
		{name: "browser pairing", pair: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			store := setupFile(t, pending)
			// A decoder error can include an untrusted field name. It must not
			// become a diagnostic or leak into the result of a different setup.
			path := writeSetupRecord(t, store, pending.OperationID, []byte(`{"private-marker":true}`))
			const relay = "https://other.example"
			var logs bytes.Buffer
			discoveries, installations := 0, 0
			client := fakeHTTP(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "other.example" {
					t.Fatal("contacted unrelated relay", r.URL)
				}
				switch r.URL.Path {
				case "/.well-known/windshare":
					discoveries++
					if scenario.key != "" {
						return nil, errors.New("offline")
					}
					if scenario.pair {
						return response(200, discovery{Version: 1, RelayURL: relay, Access: "restricted", ConsoleURL: relay})
					}
					return response(200, discovery{Version: 1, RelayURL: relay, Access: "open"})
				case "/api/enrollments":
					return response(200, enrollmentResponse{ID: "enrolled", UserCode: "CODE", VerificationURL: relay,
						IntervalMS: minimumPollIntervalMS, ExpiresAt: now.Add(time.Minute).UnixMilli()})
				case "/api/enrollments/claim":
					return response(200, credentialResponse{ID: "device", AccessKey: "paired-key"})
				case "/api/enrollments/installed":
					installations++
					return response(200, struct{}{})
				default:
					t.Fatal(r.URL)
					return nil, nil
				}
			})
			service := New(Dependencies{Store: store, Now: func() time.Time { return now }, Network: Network{client: client},
				Log: slog.New(slog.NewJSONHandler(&logs, nil))})
			result, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile,
				DeviceName: "Desktop", Anonymous: scenario.guest, AccessKey: scenario.key}, nil)
			if err != nil || result.RelayURL != relay || discoveries != 1 || (installations == 1) != scenario.pair {
				t.Fatalf("setup: err=%v discoveries=%d installations=%d", err, discoveries, installations)
			}
			if len(result.IsolatedRecords) != 1 || result.IsolatedRecords[0].Path != path ||
				strings.Contains(result.IsolatedRecords[0].Reason, "private-marker") ||
				strings.Contains(logs.String(), "private-marker") || strings.Count(logs.String(), "relay_setup_record_isolated") != 1 {
				t.Fatal("missing, duplicated or unsafe isolation diagnostics")
			}
			saved, err := store.Load()
			key := scenario.key
			if scenario.pair {
				key = "paired-key"
			}
			if err != nil || saved.onlyPairing() != nil || len(saved.Profiles) != 2 ||
				saved.Profiles[1].PublicURL != relay || saved.Profiles[1].AccessKey != key {
				t.Fatal("unexpected installed profiles", err)
			}
		})
	}
}

func TestBadRecordsDoNotDisplaceValidPairingOrRevocation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pending := pendingCredential(now).onlyPairing()
	store := setupFile(t, pending)
	raw, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	// A copy under the wrong name can sort before or after the original.
	writeSetupRecord(t, store, "aaa", raw)
	writeSetupRecord(t, store, "zzz", raw)
	writeSetupRecord(t, store, "invalid", []byte(`{"stage":"revoking","data":{"claim_secret":"incomplete"}}`))
	writeSetupRecord(t, store, "oversized", bytes.Repeat([]byte{'x'}, 300*1024))
	writeSetupRecord(t, store, "truncated", []byte("{"))
	saved, err := store.Load()
	if err != nil || len(saved.isolated) != 5 || len(saved.revocations) != 0 ||
		saved.onlyPairing() == nil || saved.onlyPairing().OperationID != pending.OperationID {
		t.Fatal("valid installation lost", err)
	}
	calls := 0
	offline := errors.New("offline")
	deps := Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "other.example" && r.Method == http.MethodGet {
			return nil, offline
		}
		calls++
		if r.URL.Host != "private.example" || r.URL.Path != "/api/enrollments/cancel" {
			t.Fatal("unexpected request", r.URL)
		}
		if calls == 1 {
			return nil, offline
		}
		return response(200, struct{}{})
	})}
	service := New(deps)
	if _, err := service.Run(t.Context(), Request{URL: "https://other.example", Operation: AddProfile, AccessKey: "manual"}, nil); err != nil {
		t.Fatal("unrelated manual installation blocked", err)
	}
	if err := service.StopOperation(t.Context(), PairingReceipt{OperationID: "zzz"}, AbandonPairing); !errors.Is(err, ErrDamagedSetup) || calls != 0 {
		t.Fatal("mismatched record was used to cancel", err)
	}
	if err := service.Cancel(t.Context(), pending.RelayURL); !errors.Is(err, ErrRevocationPending) {
		t.Fatal("revocation was not retained", err)
	}
	if err := New(deps).StopOperation(t.Context(), pending.receipt(), AbandonPairing); err != nil || calls != 2 {
		t.Fatal("revocation could not be retried after restart", err)
	}
	saved, err = store.Load()
	if err != nil || saved.onlyPairing() != nil || len(saved.revocations) != 0 || len(saved.isolated) != 5 {
		t.Fatal("unexpected state after cancellation", err)
	}
}

func TestValidPairingResumesWithDamagedSibling(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pending := expiredPending(now)
	setExpiry(pending, now.Add(time.Minute).UnixMilli())
	store := setupFile(t, pending)
	// A case-sensitive volume can contain two distinct names for the same
	// folded ID. A damaged sibling must not claim the valid operation.
	other := strings.ToUpper(pending.OperationID)
	if _, err := os.Stat(filepath.Join(statefile.StateDirectory(store.Settings.Path), recordName(other))); !errors.Is(err, os.ErrNotExist) {
		other = "another"
	}
	writeSetupRecord(t, store, other, []byte("{"))
	var confirmed int
	service := New(Dependencies{Store: store, Now: func() time.Time { return now },
		Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "private.example" {
				t.Fatal("unexpected relay", r.URL)
			}
			switch r.URL.Path {
			case "/api/enrollments/claim":
				return response(200, credentialResponse{ID: "resumed", AccessKey: "resumed-key"})
			case "/api/enrollments/installed":
				confirmed++
				return response(200, struct{}{})
			default:
				t.Fatal("restarted an existing pairing", r.URL)
				return nil, nil
			}
		})})
	result, err := service.Run(t.Context(), Request{Operation: AddProfile, URL: pending.RelayURL}, nil)
	if err != nil || confirmed != 1 || result.CredentialID != "resumed" || len(result.IsolatedRecords) != 1 {
		t.Fatal("could not resume valid installation", err)
	}
}

func TestIsolatedRecordCannotBeCancelledOrOverwritten(t *testing.T) {
	pending := pendingCredential(time.Now()).onlyPairing()
	store := setupFile(t, pending)
	writeSetupRecord(t, store, pending.OperationID, []byte(`{"stage":"installing","data":{}}`))
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
		t.Fatal("contacted an unverified destination")
		return nil, nil
	})})
	if err := service.Cancel(t.Context(), pending.RelayURL); !errors.Is(err, ErrDamagedSetup) {
		t.Fatal("URL cancellation concealed missing authority", err)
	}
	if err := service.StopOperation(t.Context(), pending.receipt(), AbandonPairing); !errors.Is(err, ErrDamagedSetup) {
		t.Fatal("operation cancellation concealed missing authority", err)
	}
	if _, err := store.Update(t.Context(), func(s *Snapshot) error { s.seedPairing(pending); return nil }); !errors.Is(err, ErrDamagedSetup) {
		t.Fatal("an isolated filename was available for reuse", err)
	}
}

func TestMultipleValidPairingsForSameRelayRemainAConflict(t *testing.T) {
	pending := pendingCredential(time.Now()).onlyPairing()
	store := setupFile(t, pending)
	other := *pending
	other.OperationID = "second"
	other.RelayURL = "wss://PRIVATE.example:443/"
	data, err := json.Marshal(&other)
	if err != nil {
		t.Fatal(err)
	}
	writeSetupRecord(t, store, other.OperationID, data)
	if _, err := store.Load(); !errors.Is(err, errConflictingSetups) {
		t.Fatal("ambiguous pairings silently resolved", err)
	}
	if _, err := store.Update(t.Context(), func(*Snapshot) error {
		t.Fatal("ambiguous state allowed a write")
		return nil
	}); !errors.Is(err, errConflictingSetups) {
		t.Fatal("missing conflict on write", err)
	}
}
