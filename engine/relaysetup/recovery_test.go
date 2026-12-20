package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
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
	pending := before.PendingFor(request.URL)
	if len(before.Profiles) != 0 || pending == nil || pending.credential().ID != issued.ID {
		t.Fatal("interrupted installation must retain the claimed credential without publishing it")
	}
	confirmations := 0
	network := fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != request.URL+"/api/enrollments/installed" {
			t.Fatal("resume repeated an earlier pairing step", r.Method, r.URL)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["enrollment_id"] != pending.enrollment().ID || body["claim_secret"] != pending.ClaimSecret {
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
	if err != nil || after.PendingFor(request.URL) != nil || len(after.Profiles) != 1 || after.Profiles[0].AccessKey != issued.AccessKey {
		t.Fatal("resume did not commit the claimed key and retire the pending installation", err)
	}
}
