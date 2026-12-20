package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func expiredPending(now time.Time) *PendingSetup {
	return &PendingSetup{RelayRevision: prior().relayRevision("https://private.example"),
		OperationID: "operation", RelayURL: "https://private.example", ConsoleURL: "https://private.example",
		DeviceName: "Laptop", ClaimSecret: encode(make([]byte, claimSecretBytes)), Operation: AddProfile,
		phase: awaiting{Enrollment: enrollment{ID: "enrollment", UserCode: "ABCD-EFGH", VerificationURL: "https://private.example/",
			IntervalMS: 5000, ExpiresAt: now.Add(-time.Minute).UnixMilli()}}}
}
func setExpiry(pending *PendingSetup, expires int64) {
	switch phase := pending.phase.(type) {
	case awaiting:
		phase.Enrollment.ExpiresAt = expires
		pending.phase = phase
	case installing:
		phase.Enrollment.ExpiresAt = expires
		pending.phase = phase
	}
}
func TestExpiredEnrollmentCanBeRestartedWithoutChangingSelections(t *testing.T) {
	now := time.Unix(100, 0)
	saved := prior()
	saved.seedPairing(expiredPending(now))
	store := &memoryStore{saved: saved}
	service := New(Dependencies{Store: store, Now: func() time.Time { return now },
		Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
			t.Fatal("expired enrollment contacted server")
			return nil, nil
		})})
	_, err := service.Run(t.Context(), Request{URL: saved.onlyPairing().RelayURL, Operation: AddProfile}, nil)
	if !errors.Is(err, ErrExpired) || store.saved.onlyPairing() != nil || len(store.saved.Profiles) != 1 ||
		store.saved.ActiveRelays[0] != prior().ActiveRelays[0] {
		t.Fatalf("expired transaction remained installed or blocked: %v", err)
	}
}
func TestCancellationOfClaimedCredentialDoesNotInstallIt(t *testing.T) {
	now := time.Unix(100, 0)
	saved := prior()
	saved.seedPairing(expiredPending(now))
	saved.seedPairing(saved.onlyPairing().withPhase(installing{Enrollment: saved.onlyPairing().enrollment(), Credential: credential{ID: "credential", AccessKey: "claimed-key"}}))
	store := &memoryStore{saved: saved}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/enrollments/cancel" {
			t.Fatal(req.URL)
		}
		return response(200, map[string]bool{"ok": true})
	})})
	if err := service.Cancel(t.Context(), saved.onlyPairing().RelayURL); err != nil {
		t.Fatal(err)
	}
	if store.saved.onlyPairing() != nil || len(store.saved.Profiles) != 1 {
		t.Fatal("cancellation installed credential")
	}
}
func TestCancellationInterruptsAnActiveApprovalAndSerializesStorage(t *testing.T) {
	now := time.Unix(100, 0)
	saved := prior()
	saved.seedPairing(expiredPending(now))
	setExpiry(saved.onlyPairing(), now.Add(time.Minute).UnixMilli())
	store := &memoryStore{saved: saved}
	waiting := make(chan struct{})
	service := New(Dependencies{Store: store, Now: func() time.Time { return now },
		Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/enrollments/cancel" {
				return response(200, map[string]bool{"ok": true})
			}
			return response(202, map[string]any{"error": "authorization_pending", "retry_after_ms": 5000})
		}),
		Wait: func(ctx context.Context, _ time.Duration) error { close(waiting); <-ctx.Done(); return ctx.Err() },
	})
	result := make(chan error, 1)
	request := Request{URL: saved.onlyPairing().RelayURL, Operation: AddProfile}
	go func() { _, err := service.Run(t.Context(), request, nil); result <- err }()
	<-waiting
	if _, err := service.Run(t.Context(), request, nil); !errors.Is(err, ErrSetupRunning) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := service.Cancel(ctx, request.URL); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(<-result, context.Canceled) || store.saved.onlyPairing() != nil {
		t.Fatal("approval was not cancelled")
	}
}
