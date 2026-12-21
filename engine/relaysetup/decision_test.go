package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

func TestInstallationDecisionsCannotTargetAnotherAttempt(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	request := Request{URL: p.RelayURL, Operation: AddProfile, DeviceName: "Laptop"}
	store := &memoryStore{saved: prior()}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		t.Fatal("a stale decision reached the network", r.URL)
		return nil, nil
	})})
	next := *p
	next.Generation++
	for _, current := range []*installationRecord{nil, &next} {
		store.saved.seedInstallation(current)
		for _, action := range []InstallationAction{ResumeInstallation, RestartInstallation, ReplaceInstallation, AbandonInstallation} {
			request.Installation = InstallationDecision{Action: action, Attempt: p.attempt()}
			request.AccessKey = ""
			if action == ReplaceInstallation {
				request.AccessKey = "manual"
			}
			if _, err := service.Run(t.Context(), request, nil); !errors.Is(err, ErrSetupSuperseded) {
				t.Fatalf("%s did not reject a stale attempt: %v", action, err)
			}
		}
	}
}

func TestSwitchingAccessNeedsConsentAndRechecksOwnership(t *testing.T) {
	store := &memoryStore{saved: pendingCredential(time.Now())}
	p := store.saved.onlyInstallation()
	input := Request{URL: p.RelayURL, Operation: AddProfile}
	calls := 0
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/.well-known/windshare" {
			t.Fatal(r.URL)
		}
		// The CLI takes over while the desktop is probing the manual key's relay.
		next := *p
		next.Generation++
		store.saved.seedInstallation(&next)
		return nil, errors.New("offline")
	})})
	for _, guest := range []bool{true, false} {
		input.Anonymous = guest
		if !guest {
			input.AccessKey = "manual"
		}
		_, err := service.Run(t.Context(), input, nil)
		interrupted, ok := errors.AsType[*InterruptedInstallation](err)
		if !errors.Is(err, ErrInstallationPending) || !ok || interrupted.Attempt != p.attempt() || calls != 0 {
			t.Fatalf("implicit replacement (guest=%v): calls=%d err=%v", guest, calls, err)
		}
	}
	input.Installation = InstallationDecision{Action: ReplaceInstallation, Attempt: p.attempt()}
	if _, err := service.Run(t.Context(), input, nil); !errors.Is(err, ErrSetupSuperseded) || calls != 1 || store.saved.onlyInstallation().Generation != p.Generation+1 || len(store.saved.revocations) != 0 {
		t.Fatalf("replacement displaced the CLI: calls=%d err=%v", calls, err)
	}
}

func TestDisplayedInstallationCanResumeOrBeAbandoned(t *testing.T) {
	for _, action := range []InstallationAction{ResumeInstallation, AbandonInstallation} {
		store := &memoryStore{saved: pendingCredential(time.Now())}
		p := store.saved.onlyInstallation()
		input := Request{Operation: AddProfile, URL: p.RelayURL, Installation: InstallationDecision{Action: action, Attempt: p.attempt()}}
		want := "/api/enrollments/installed"
		if action == AbandonInstallation {
			want = "/api/enrollments/cancel"
		}
		calls := 0
		service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path != want {
				t.Fatal(r.URL)
			}
			return response(200, struct{}{})
		})})
		result, err := service.Run(t.Context(), input, nil)
		if err != nil || calls != 1 || store.saved.HasPendingInstallation(input.URL) || len(store.saved.revocations) != 0 || (result.CredentialID == p.Credential.ID) != (action == ResumeInstallation) {
			t.Fatalf("%s: calls=%d err=%v", action, calls, err)
		}
	}
}

func TestFullImportDismissesBrowserBeforeAnotherPoll(t *testing.T) {
	store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
	const relay = "https://private.example"
	claims, cancels := 0, 0
	service := New(Dependencies{Store: store, Wait: func(_ context.Context, _ time.Duration) error {
		return store.Settings.Replace(prior().Config)
	}, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/.well-known/windshare":
			return response(200, discovery{Version: 1, RelayURL: relay, ConsoleURL: relay, Access: "restricted"})
		case "/api/enrollments":
			return enrollmentReply(relay, time.Now())
		case "/api/enrollments/claim":
			claims++
			if claims > 1 {
				t.Fatal("kept polling after import")
			}
			return response(http.StatusAccepted, map[string]any{"error": codeAuthorizationPending, "retry_after_ms": 5000})
		case "/api/enrollments/cancel":
			cancels++
			return response(200, struct{}{})
		}
		t.Fatal(r.URL)
		return nil, nil
	})})
	_, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop"}, nil)
	if !errors.Is(err, ErrSettingsChanged) || claims != 1 || cancels != 1 {
		t.Fatalf("claims=%d dismissals=%d err=%v", claims, cancels, err)
	}
}

func TestDamagedReceiptCannotCertifyCleanupOrBlockValidWork(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	queueRevocation(t, store, p)
	damaged := filepath.Join(store.Settings.Path+".state", recordName(p.OperationID))
	if err := os.WriteFile(damaged, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	valid := *p
	valid.OperationID = encode([]byte("0123456789abcdef"))
	queueRevocation(t, store, &valid)
	calls := 0
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/api/enrollments/cancel" {
			t.Fatal(r.URL)
		}
		return response(200, struct{}{})
	})})
	if err := service.Cleanup(t.Context(), p.RelayURL); !errors.Is(err, ErrDamagedRecord) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if err := service.Cancel(t.Context(), p.RelayURL); !errors.Is(err, ErrDamagedRecord) {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.revocations) != 0 || saved.invalidRecords != 1 {
		t.Fatalf("corrupt record blocked cleanup: %v", err)
	}
}
