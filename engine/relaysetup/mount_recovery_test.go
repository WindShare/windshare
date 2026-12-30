package relaysetup

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

const (
	unresolvedBase = "https://private.example/é%2Fx"
	separatedBase  = "https://private.example/%C3%A9/x"
	escapedBase    = "https://private.example/%C3%A9%2Fx"
)

func interruptedFirstPairing(t *testing.T) (FileStore, *installationRecord) {
	t.Helper()
	store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
	p := pendingCredential(time.Now()).onlyInstallation()
	p.RelayURL = unresolvedBase
	p.ConsoleURL = "https://private.example/issuer"
	// Both dialers wrote the same first-install receipt despite dialing
	// different mounts. The empty profile digest cannot identify either one.
	empty := sha256.Sum256([]byte(`{"profiles":[]}`))
	p.RelayRevision = PairingRevision{Profile: encode(empty[:])}
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		s.trackInstallation(p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return store, p
}

func openRelayWithUnverifiedSpelling(t *testing.T, store Store) *Service {
	t.Helper()
	return New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/.well-known/windshare" {
			t.Fatal("unexpected pairing request", r.URL)
		}
		return response(http.StatusOK, discovery{Version: 1, Access: "open", RelayURL: unresolvedBase})
	})})
}

func TestOpenRelayDiscoveryCannotDiscardAnUnverifiedPairing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		anonymous bool
	}{
		{"guest", true},
		{"refresh", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, old := interruptedFirstPairing(t)
			service := openRelayWithUnverifiedSpelling(t, store)
			request := Request{URL: escapedBase, Operation: AddProfile, Anonymous: tc.anonymous}
			result, err := service.Run(t.Context(), request, nil)
			if err != nil || result.RelayURL != escapedBase || result.Revocations != RevocationClear {
				t.Fatalf("add explicit mount: result=%+v err=%v", result, err)
			}
			saved, err := store.Load()
			if err != nil || len(saved.Profiles) != 1 || saved.Profiles[0].PublicURL != escapedBase || saved.Profiles[0].AccessKey != "" {
				t.Fatal("open relay was not saved independently", err)
			}
			if !old.owns(saved.recordedInstallation(unresolvedBase)) || len(saved.revocations) != 0 {
				t.Fatal("discovery replaced an unrelated pairing or scheduled its revocation")
			}
		})
	}
}

func TestGuestCommitRejectsPairingStartedDuringDiscovery(t *testing.T) {
	other := pendingCredential(time.Now()).onlyInstallation()
	other.RelayURL = escapedBase
	store := &editedBeforeTakeover{memoryStore: &memoryStore{saved: prior()}, edit: func(current *Snapshot) {
		current.seedInstallation(other)
	}}
	service := openRelayWithUnverifiedSpelling(t, store)
	_, err := service.Commit(t.Context(), Request{URL: escapedBase, Operation: AddProfile, Anonymous: true}, nil)
	if !errors.Is(err, ErrSetupSuperseded) || !other.owns(store.saved.recordedInstallation(escapedBase)) ||
		store.saved.ProfileNumber(escapedBase) != 0 || len(store.saved.revocations) != 0 {
		t.Fatal("guest setup displaced a concurrent pairing", err)
	}
}

func TestAmbiguousInstallationNeedsFreshAuthorization(t *testing.T) {
	store, pending := interruptedFirstPairing(t)
	var cancellations int
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != pending.ConsoleURL+"/api/enrollments/cancel" {
			t.Fatal("unexpected request", r.URL)
		}
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["enrollment_id"] != pending.EnrollmentID || body["claim_secret"] != pending.ClaimSecret {
			t.Fatal("cancellation did not use the original grant")
		}
		cancellations++
		if cancellations == 1 {
			return nil, errors.New("offline")
		}
		return response(http.StatusOK, struct{}{})
	})})
	view, err := service.Recovery()
	if err != nil || len(view.Relays) != 1 || view.Relays[0].RelayURL != unresolvedBase || view.Relays[0].Installation == nil {
		t.Fatal("recovery assigned the receipt to a different mount", err)
	}
	offer := view.Relays[0].Installation
	if offer.Options != UnverifiedMount {
		t.Fatal("an unknown target must only offer discard")
	}
	for _, action := range []InstallationAction{"", ResumeInstallation, RestartInstallation, ReplaceInstallation} {
		req := Request{URL: unresolvedBase, Operation: AddProfile}
		if action != "" {
			req.Installation = InstallationDecision{Action: action, Attempt: offer.Attempt}
		}
		if action == ReplaceInstallation {
			req.AccessKey = "manual"
		}
		_, err := service.Run(t.Context(), req, nil)
		interrupted, ok := errors.AsType[*InterruptedInstallation](err)
		if !errors.Is(err, ErrSettingsChanged) || !ok || interrupted.InstallationOffer != *offer {
			t.Fatalf("accepted action %q on an unknown mount: %v", action, err)
		}
	}
	discard := Request{URL: unresolvedBase, Operation: AddProfile, Installation: InstallationDecision{Action: AbandonInstallation, Attempt: offer.Attempt}}
	if _, err := service.Run(t.Context(), discard, nil); !errors.Is(err, ErrRevocationPending) || cancellations != 1 {
		t.Fatal("lost the original revocation on interruption", err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.Profiles) != 0 || len(saved.installations) != 0 || saved.revocationStatus(unresolvedBase) != RevocationDue {
		t.Fatal("discard published a credential or lost the receipt", err)
	}
	for _, other := range []string{separatedBase, escapedBase} {
		if err := service.Cleanup(t.Context(), other); err != nil || cancellations != 1 {
			t.Fatal("another mount claimed cleanup", err)
		}
	}
	if err := service.Cleanup(t.Context(), unresolvedBase); err != nil || cancellations != 2 {
		t.Fatal("cleanup could not retry against the issuing console", err)
	}
	authorizeFreshMount(t, store, unresolvedBase)
}

func TestFreshAuthorizationPreservesUnverifiedPairing(t *testing.T) {
	store, old := interruptedFirstPairing(t)
	authorizeFreshMount(t, store, escapedBase)
	saved, err := store.Load()
	if err != nil || !old.owns(saved.recordedInstallation(unresolvedBase)) || len(saved.revocations) != 0 {
		t.Fatal("fresh authorization consumed the historical pairing", err)
	}
}

func freshMountNetwork(afterClaim fakeHTTP) Network {
	const console = "https://private.example"
	return fakeNetwork(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/.well-known/windshare":
			return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: unresolvedBase, ConsoleURL: console})
		case "/api/enrollments":
			return enrollmentReply(console, time.Now())
		case "/api/enrollments/claim":
			return response(http.StatusOK, credentialResponse{ID: "fresh", AccessKey: "fresh-key"})
		}
		return afterClaim(r)
	})
}

func authorizeFreshMount(t *testing.T, store FileStore, address string) {
	t.Helper()
	service := New(Dependencies{Store: store, Network: freshMountNetwork(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/enrollments/installed" {
			return response(http.StatusOK, struct{}{})
		}
		t.Fatal("unexpected pairing request", r.URL)
		return nil, nil
	})})
	result, err := service.Run(t.Context(), Request{URL: address, Operation: AuthorizeDevice, DeviceName: "Laptop"}, nil)
	if err != nil || result.RelayURL != escapedBase || result.CredentialID != "fresh" {
		t.Fatal("could not independently authorize the newly entered address", err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.Profiles) != 1 || saved.Profiles[0].PublicURL != escapedBase || saved.Profiles[0].AccessKey != "fresh-key" {
		t.Fatal("wrong target or credential after fresh authorization", err)
	}
}

func interruptedPairingsAtBothSpellings(t *testing.T) (FileStore, *installationRecord, *installationRecord) {
	t.Helper()
	store, p := interruptedFirstPairing(t)
	explicit := *p
	explicit.OperationID = "other"
	explicit.EnrollmentID = "other-enrollment"
	explicit.RelayURL = escapedBase
	explicit.Credential.AccessKey = "other-key"
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		explicit.RelayRevision = s.relayRevision(escapedBase)
		s.trackInstallation(&explicit)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return store, p, &explicit
}

func TestGuestAfterImportRetiresOnlyTheSelectedPairing(t *testing.T) {
	store, old, explicit := interruptedPairingsAtBothSpellings(t)
	if err := store.Settings.Replace(relayconfig.Config{Profiles: []relayprofile.Candidate{}}); err != nil {
		t.Fatal(err)
	}
	service := openRelayWithUnverifiedSpelling(t, store)
	result, err := service.Commit(t.Context(), Request{URL: escapedBase, Operation: AddProfile, Anonymous: true}, nil)
	if err != nil || result.RelayURL != escapedBase || result.Revocations != RevocationDue {
		t.Fatalf("guest replacement after import: result=%+v err=%v", result, err)
	}
	saved, err := store.Load()
	if err != nil || !old.owns(saved.recordedInstallation(unresolvedBase)) || saved.recordedInstallation(escapedBase) != nil {
		t.Fatal("replacement retired the wrong installation", err)
	}
	if len(saved.revocations) != 1 || saved.revocations[explicit.OperationID].EnrollmentID != explicit.EnrollmentID {
		t.Fatal("revocation must belong to the invalidated explicit pairing")
	}
}

func TestUnverifiedReceiptDoesNotCaptureAnExplicitInstallation(t *testing.T) {
	store, p, explicit := interruptedPairingsAtBothSpellings(t)
	service := New(Dependencies{Store: store})
	view, err := service.Recovery()
	if err != nil || len(view.Relays) != 2 {
		t.Fatal("ambiguous and explicit targets were combined", err)
	}
	for _, row := range view.Relays {
		if row.Installation == nil || (row.Installation.Options == CanResume) != (row.RelayURL == escapedBase) {
			t.Fatal("only the explicit installation may resume")
		}
	}
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		if err := s.retire(s.installationFor(unresolvedBase)); err != nil {
			return err
		}
		return s.retire(s.installationFor(escapedBase))
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []*installationRecord{p, explicit} {
		receipts := saved.revocationsFor(target.RelayURL)
		if len(receipts) != 1 || receipts[0].OperationID != target.OperationID {
			t.Fatal("cleanup grouped distinct grants under one target")
		}
	}
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		delete(s.revocations, p.OperationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service = New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		t.Fatal("a stale retry attempted to revoke a different grant", r.URL)
		return nil, nil
	})})
	if err := service.RetryRevocations(t.Context(), []RevocationRef{saved.revocations[p.OperationID].reference()}); err != nil {
		t.Fatal(err)
	}
	if err := service.Cleanup(t.Context(), unresolvedBase); err != nil {
		t.Fatal(err)
	}
}

func TestRepeatedCancelNeverFollowsTheAddressToAnotherPairing(t *testing.T) {
	for _, offline := range []bool{false, true} {
		store, original, independent := interruptedPairingsAtBothSpellings(t)
		calls := 0
		deps := Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["enrollment_id"] != original.EnrollmentID {
				t.Fatal("repeated cancel reached another grant")
			}
			calls++
			if offline && calls == 1 {
				return nil, errors.New("offline")
			}
			return response(http.StatusOK, struct{}{})
		})}
		err := New(deps).Cancel(t.Context(), unresolvedBase)
		if offline && !errors.Is(err, ErrRevocationPending) || !offline && err != nil {
			t.Fatal(err)
		}
		if err := New(deps).Cancel(t.Context(), unresolvedBase); !errors.Is(err, ErrNoPendingSetup) || calls != 1 {
			t.Fatalf("second cancel: calls=%d err=%v", calls, err)
		}
		if offline {
			if err := New(deps).Cleanup(t.Context(), unresolvedBase); err != nil || calls != 2 {
				t.Fatal("original revocation was not retried", err)
			}
		}
		saved, err := store.Load()
		if err != nil || !independent.owns(saved.installationFor(unresolvedBase)) || len(saved.revocations) != 0 {
			t.Fatal("the independent pairing is no longer recoverable from the pasted address", err)
		}
	}
}

func TestOverlappingPairingInputsRequireAnExplicitTarget(t *testing.T) {
	store, old, explicit := interruptedPairingsAtBothSpellings(t)
	explicit.InputURL = "https://other.example/é%2Fx"
	if explicit.validate() == nil {
		t.Fatal("accepted cancellation input from another relay")
	}
	explicit.InputURL = unresolvedBase
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		s.trackInstallation(explicit)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
		t.Fatal("ambiguous action reached the console")
		return nil, nil
	})})
	if err := service.Cancel(t.Context(), unresolvedBase); !errors.Is(err, errAmbiguousTarget) {
		t.Fatal("picked a pairing by map order", err)
	}
	if _, err := store.Update(t.Context(), func(s *Snapshot) error {
		if err := s.retire(old); err != nil {
			return err
		}
		return s.retire(explicit)
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.Cleanup(t.Context(), unresolvedBase); !errors.Is(err, errAmbiguousTarget) {
		t.Fatal("combined two distinct recovery rows", err)
	}
}

func TestAmbiguousCancellationProtectsAdoptedKey(t *testing.T) {
	for _, address := range []string{separatedBase, escapedBase} {
		store, pending := interruptedFirstPairing(t)
		if err := store.Settings.Replace(relayconfig.Config{Profiles: []relayprofile.Candidate{
			{PublicURL: address, AccessKey: pending.Credential.AccessKey},
		}}); err != nil {
			t.Fatal(err)
		}
		service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			t.Fatal("revoked a credential still in use", r.URL)
			return nil, nil
		})})
		if err := service.Cancel(t.Context(), unresolvedBase); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPastedCancellationRequiresTheOriginalPairingInput(t *testing.T) {
	for _, tc := range []struct {
		input      string
		oldReceipt bool
	}{
		{unresolvedBase, false},
		{escapedBase, false},
		{unresolvedBase, true},
	} {
		store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
		if tc.oldReceipt {
			var old *installationRecord
			store, old = interruptedFirstPairing(t)
			queueRevocation(t, store, old)
		}
		calls := 0
		deps := Dependencies{Store: store, Network: freshMountNetwork(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/enrollments/installed":
				return response(200, "lost acknowledgement")
			case "/api/enrollments/cancel":
				calls++
				if calls == 1 {
					return nil, errors.New("offline")
				}
				return response(200, struct{}{})
			default:
				t.Fatal(r.URL)
				return nil, nil
			}
		})}
		_, err := New(deps).Run(t.Context(), Request{URL: tc.input, Operation: AuthorizeDevice, DeviceName: "Laptop"}, nil)
		offer, ok := errors.AsType[*InterruptedInstallation](err)
		if !ok {
			t.Fatal("expected a resumable pairing", err)
		}
		if tc.input == escapedBase || tc.oldReceipt {
			if err := New(deps).Cancel(t.Context(), unresolvedBase); !errors.Is(err, ErrNoPendingSetup) || calls != 0 {
				t.Fatal("an unrelated spelling or a historical retry authorized cancellation", err)
			}
		}
		target := tc.input
		if tc.oldReceipt {
			target = offer.CancelTarget()
		}
		err = New(deps).Cancel(t.Context(), target)
		failure, ok := errors.AsType[*PendingRevocation](err)
		if !ok || calls != 1 {
			t.Fatal("could not cancel the fresh claim", err)
		}
		if tc.oldReceipt {
			target = failure.RetryTarget
		}
		if err := New(deps).Cleanup(t.Context(), target); err != nil || calls != 2 {
			t.Fatal("could not retry the fresh claim", err)
		}
		saved, err := store.Load()
		if err != nil || (saved.revocationStatus(unresolvedBase) == RevocationDue) != tc.oldReceipt || saved.revocationStatus(escapedBase) != RevocationClear {
			t.Fatal("retry did not preserve the original receipt boundary", err)
		}
	}
}
