package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func setupRecovery(t *testing.T, err error) Recovery {
	t.Helper()
	var failure *SetupError
	if !errors.As(err, &failure) {
		t.Fatalf("setup failure has no recovery outcome: %v", err)
	}
	return failure.Recovery
}

func TestAccessKeyAdviceFollowsFailureAndRecovery(t *testing.T) {
	discovery := &transportError{route: routeUserNetwork, method: http.MethodGet, cause: context.DeadlineExceeded}
	proxied := &transportError{route: routeProxy, method: http.MethodGet, cause: context.DeadlineExceeded}
	console := &transportError{route: routePublicDial, method: http.MethodPost, cause: context.DeadlineExceeded}
	for _, tc := range []struct {
		name   string
		action RecoveryAction
		cause  error
		want   bool
	}{
		{"direct discovery", RecoveryRestart, discovery, false},
		{"proxied discovery", RecoveryRestart, proxied, true},
		{"initial console dial", RecoveryRestart, &unsentError{console}, true},
		{"initial public address check", RecoveryRestart, &unsentError{ErrPublicAddress}, true},
		{"access denied", RecoveryRestart, ErrDenied, true},
		{"saved pairing", RecoveryContinue, console, true},
		{"saved address check", RecoveryContinue, ErrPublicAddress, true},
		{"approval denied", RecoveryContinue, ErrDenied, true},
		{"console mismatch", RecoveryContinue, ErrConsoleMismatch, false},
		{"revocation", RecoveryRevoke, console, false},
		{"cancellation", RecoveryRetryCancel, ErrPublicAddress, false},
		{"unconfirmed storage", RecoveryUnknown, errors.Join(console, ErrDenied), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := &SetupError{Recovery: Recovery{Action: tc.action}, cause: tc.cause}
			if got := failure.SuggestAccessKey(); got != tc.want {
				t.Fatalf("suggest=%t recovery=%s cause=%v", got, tc.action, tc.cause)
			}
		})
	}
}

func TestSetupRecoveryDescribesAvailableAction(t *testing.T) {
	now := time.Unix(100, 0)
	pending := expiredPending(now)
	setExpiry(pending, now.Add(time.Minute).UnixMilli())
	request := Request{URL: pending.RelayURL, Operation: AddProfile}
	for _, scenario := range []struct {
		name            string
		phase           setupPhase
		change          func(*Snapshot, *Request)
		action          RecoveryAction
		wantErr         error
		settingsChanged bool
	}{
		{name: "discovery", action: RecoveryRestart, wantErr: context.Canceled},
		{name: "requesting", phase: requesting{}, action: RecoveryContinue, wantErr: context.Canceled},
		{name: "approval", phase: pending.phase, action: RecoveryContinue, wantErr: context.Canceled},
		{name: "installation", phase: installing{Enrollment: pending.enrollment(), Credential: credential{ID: "credential", AccessKey: "key"}},
			action: RecoveryContinue, wantErr: context.Canceled},
		{name: "revocation", action: RecoveryRevoke, wantErr: context.Canceled,
			change: func(saved *Snapshot, _ *Request) {
				saved.trackRevocation(revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.enrollment().ID})
			}},
		{name: "changed settings", phase: pending.phase, action: RecoveryCancel, wantErr: ErrSettingsChanged, settingsChanged: true,
			change: func(saved *Snapshot, _ *Request) { saved.Profiles = append(saved.Profiles, pending.profile("new-key")) }},
		{name: "other entry point", phase: pending.phase, action: RecoveryContinue, wantErr: context.Canceled,
			change: func(_ *Snapshot, request *Request) { request.Operation = AuthorizeDevice }},
		{name: "key import", phase: pending.phase, action: RecoveryReplace, wantErr: ErrPendingSetup,
			change: func(_ *Snapshot, request *Request) { request.AccessKey = "replacement-key" }},
		{name: "key import conflict", phase: pending.phase, action: RecoveryReplace, wantErr: ErrPendingSetup, settingsChanged: true,
			change: func(saved *Snapshot, request *Request) {
				saved.Profiles = append(saved.Profiles, pending.profile("new-key"))
				request.AccessKey = "replacement-key"
			}},
		{name: "other relay", phase: pending.phase, action: RecoveryRestart, wantErr: context.Canceled,
			change: func(_ *Snapshot, request *Request) { request.URL = "https://other.example" }},
		{name: "expired", phase: expiredPending(now).phase, action: RecoveryRestart, wantErr: ErrExpired},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			saved, request := prior(), request
			if scenario.phase != nil {
				saved.seedPairing(pending.withPhase(scenario.phase))
			}
			if scenario.change != nil {
				scenario.change(&saved, &request)
			}
			store := &memoryStore{saved: saved}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			service := New(Dependencies{Store: store, Now: func() time.Time { return now },
				Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
					cancel()
					return nil, context.Canceled
				})})
			_, err := service.Run(ctx, request, nil)
			if !errors.Is(err, scenario.wantErr) {
				t.Fatalf("Run = %v, want %v", err, scenario.wantErr)
			}
			recovery := setupRecovery(t, err)
			if recovery.Action != scenario.action || recovery.RelayURL != request.URL || recovery.SettingsChanged != scenario.settingsChanged {
				t.Fatalf("recovery = %+v, want %s (settingsChanged=%t) for %s", recovery, scenario.action, scenario.settingsChanged, request.URL)
			}
			if scenario.action == RecoveryRestart && store.saved.PendingFor(request.URL) != nil {
				t.Fatal("restart would leave a blocking pending record")
			}
		})
	}
}

func TestRecoveryCannotAdoptReplacementWhileClaimIsInFlight(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	saved := prior()
	saved.seedPairing(expiredPending(now))
	setExpiry(saved.onlyPairing(), now.Add(time.Minute).UnixMilli())
	store := &memoryStore{saved: saved}
	service := New(Dependencies{Store: store, Now: func() time.Time { return now }, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/enrollments/claim" {
			t.Fatal(req.URL)
		}
		replacement := *store.saved.onlyPairing()
		replacement.OperationID = "replacement"
		store.saved.seedPairing(&replacement)
		return response(http.StatusOK, credentialResponse{ID: "old", AccessKey: "old-key"})
	})})
	_, err := service.Run(t.Context(), Request{URL: saved.onlyPairing().RelayURL, Operation: AddProfile}, nil)
	if !errors.Is(err, ErrSetupSuperseded) || setupRecovery(t, err).Action != RecoveryBlocked {
		t.Fatalf("late claim acquired cancellation authority over a replacement: %v", err)
	}
}

// A failed commit is ambiguous even when a particular store implementation
// happened to finish applying it. Recovery must not promise either outcome.
type uncertainSetupStore struct {
	*memoryStore
	loadErr error
	commit  bool
	failure error
}

func (store uncertainSetupStore) Load() (Snapshot, error) {
	if store.loadErr != nil {
		return Snapshot{}, store.loadErr
	}
	return store.memoryStore.Load()
}

func (store uncertainSetupStore) Update(ctx context.Context, change func(*Snapshot) error) (Snapshot, error) {
	if !store.commit {
		return Snapshot{}, store.failure
	}
	saved, err := store.memoryStore.Update(ctx, change)
	if err != nil {
		return saved, err
	}
	return saved, store.failure
}

func TestSetupRecoveryDoesNotGuessAfterStorageFailure(t *testing.T) {
	failure := errors.New("storage unavailable")
	for _, scenario := range []string{"load", "before commit", "after commit"} {
		t.Run(scenario, func(t *testing.T) {
			store := uncertainSetupStore{memoryStore: &memoryStore{saved: prior()}, failure: failure, commit: scenario == "after commit"}
			if scenario == "load" {
				store.loadErr = failure
			}
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, discovery{Version: 1, Access: "open", RelayURL: "https://open.example"})
			})})
			_, err := service.Run(t.Context(), Request{URL: "https://open.example", Operation: AddProfile}, nil)
			if !errors.Is(err, failure) || setupRecovery(t, err).Action != RecoveryUnknown {
				t.Fatalf("uncertain storage outcome = %v", err)
			}
			if store.commit && len(store.saved.Profiles) != 2 {
				t.Fatal("test did not exercise an error after installation")
			}
		})
	}
}
