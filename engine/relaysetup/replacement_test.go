package relaysetup

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/engine/relayconfig"
)

func replacementOffer(t *testing.T, service *Service, input Request) InstallationDecision {
	t.Helper()
	_, err := service.Run(t.Context(), input, nil)
	offer, ok := errors.AsType[*InterruptedInstallation](err)
	if !ok || !errors.Is(err, ErrInstallationPending) || offer.Attempt == "" {
		t.Fatalf("missing explicit replacement: %v", err)
	}
	return InstallationDecision{Action: ReplaceInstallation, Attempt: offer.Attempt}
}

func TestKeyReplacementUsesDisplayedRelayAfterRemoval(t *testing.T) {
	store := &memoryStore{saved: prior()}
	pending := pendingCredential(time.Now()).onlyInstallation()
	store.saved.Profiles = append(store.saved.Profiles, pending.profile(credential{AccessKey: "original"}))
	store.saved.seedInstallation(pending)
	input := Request{URL: pending.RelayURL, Operation: AddProfile, AccessKey: "manual-key"}
	var probes, cancels int
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/.well-known/windshare":
			probes++
			return nil, errors.New("offline")
		case "/api/enrollments/cancel":
			cancels++
			if store.saved.HasPendingInstallation(input.URL) || len(store.saved.Profiles) != 1 || store.saved.Profiles[0].AccessKey != input.AccessKey {
				t.Fatal("revocation started before the replacement committed")
			}
			return response(http.StatusOK, struct{}{})
		}
		t.Fatal(r.URL)
		return nil, nil
	})})
	before := replacementOffer(t, service, input)
	if err := store.saved.RemoveRelay(input.URL); err != nil {
		t.Fatal(err)
	}
	after := replacementOffer(t, service, input)
	for _, action := range []InstallationAction{"", ResumeInstallation, RestartInstallation, ReplaceInstallation} {
		stale := Request{Operation: AddProfile, URL: input.URL}
		if action != "" {
			stale.Installation = InstallationDecision{Action: action, Attempt: before.Attempt}
		}
		if action == ReplaceInstallation {
			stale.AccessKey = input.AccessKey
		}
		_, err := service.Run(t.Context(), stale, nil)
		offer, ok := errors.AsType[*InterruptedInstallation](err)
		if !errors.Is(err, ErrSettingsChanged) || !ok || offer.Options != CanReplace || offer.Attempt != after.Attempt ||
			probes != 0 || cancels != 0 || store.saved.ProfileNumber(input.URL) != 0 || !pending.owns(store.saved.onlyInstallation()) {
			t.Fatalf("action %q after removal: probes=%d cancels=%d err=%v", action, probes, cancels, err)
		}
	}
	// Editing another relay must not invalidate the choice or get rolled back.
	if err := store.saved.RemoveRelay("https://public.example"); err != nil {
		t.Fatal(err)
	}
	input.Installation = after
	result, err := service.Run(t.Context(), input, nil)
	if err != nil || result.Revocations != RevocationClear || probes != 1 || cancels != 1 || len(store.saved.Profiles) != 1 || len(store.saved.revocations) != 0 {
		t.Fatalf("replacement after removal: probes=%d cancels=%d err=%v", probes, cancels, err)
	}
}

func TestKeyReplacementRejectsChangesAfterOffer(t *testing.T) {
	for _, change := range []string{"profile", "full import"} {
		for _, when := range []string{"before confirmation", "during discovery"} {
			t.Run(change+"/"+when, func(t *testing.T) {
				store := &memoryStore{saved: pendingCredential(time.Now())}
				p := store.saved.onlyInstallation()
				input := Request{URL: p.RelayURL, Operation: AddProfile, AccessKey: "manual-key"}
				// A second edit after an existing conflict must supersede that offer too.
				store.saved.Profiles = append(store.saved.Profiles, p.profile(credential{AccessKey: "first-edit"}))
				edit := func() {
					if change == "full import" {
						store.saved.importID = "imported"
					} else {
						store.saved.Profiles[1].AccessKey = "other-key"
					}
				}
				probes := 0
				service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
					if when != "during discovery" || r.Method != http.MethodGet {
						t.Fatal("unexpected request", r.URL)
					}
					probes++
					edit()
					return nil, errors.New("offline")
				})})
				input.Installation = replacementOffer(t, service, input)
				if when == "before confirmation" {
					edit()
				}
				_, err := service.Run(t.Context(), input, nil)
				if !errors.Is(err, ErrSettingsChanged) || (probes == 1) != (when == "during discovery") ||
					!p.owns(store.saved.onlyInstallation()) || len(store.saved.revocations) != 0 {
					t.Fatalf("stale replacement: probes=%d err=%v", probes, err)
				}
				refreshed, ok := errors.AsType[*InterruptedInstallation](err)
				if change == "full import" {
					if ok {
						t.Fatal("a full import must withdraw the old offer")
					}
				} else if !ok || refreshed.Attempt == input.Installation.Attempt || store.saved.Profiles[1].AccessKey != "other-key" {
					t.Fatal("did not preserve the newer relay and refresh the replacement choice")
				}
			})
		}
	}
}

func TestRejectedKeyReplacementRetainsClaim(t *testing.T) {
	store := &memoryStore{saved: pendingCredential(time.Now())}
	p := store.saved.onlyInstallation()
	input := Request{URL: p.RelayURL, Operation: AddProfile, AccessKey: "manual"}
	deps := Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("premature cancellation", r.URL)
		}
		return nil, errors.New("offline")
	})}
	input.Installation = replacementOffer(t, New(deps), input)
	reject := func(key string, want error) {
		t.Helper()
		input.AccessKey = key
		_, err := New(deps).Run(t.Context(), input, nil)
		retry, ok := errors.AsType[*InterruptedInstallation](err)
		if !ok || !errors.Is(err, want) || retry.Attempt != input.Installation.Attempt ||
			!p.owns(store.saved.onlyInstallation()) || len(store.saved.revocations) != 0 || store.saved.SettingsRevision() != prior().SettingsRevision() {
			t.Fatal("failed save lost the original claim or its replacement choice", err)
		}
	}
	reject("invalid key", relayset.ErrCandidate)
	reject(p.Credential.AccessKey, errKeyAwaitingRevocation)
	failure := errors.New("disk unavailable")
	deps.Store = unwritableSetupStore{memoryStore: store, failure: failure}
	reject("manual", failure)

	// If the replacement might already be active, only a fresh read can
	// establish whether the original installation is still available.
	deps.Store = unwritableSetupStore{memoryStore: store, failure: relayconfig.ErrCommitUnknown}
	_, err := New(deps).Run(t.Context(), input, nil)
	if _, offered := errors.AsType[*InterruptedInstallation](err); offered || !errors.Is(err, relayconfig.ErrCommitUnknown) {
		t.Fatal("offered an unverified installation after an uncertain commit", err)
	}
}
