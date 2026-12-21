package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestPreviousCallerCannotAbandonResumedInstallation(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	input := Request{URL: p.RelayURL, Operation: AddProfile, DeviceName: "Laptop"}
	old, stop := context.WithCancel(t.Context())
	defer stop()
	started, joined := make(chan struct{}), make(chan error, 1)
	cancellations := 0
	deps := Dependencies{Store: store}
	deps.Network = fakeNetwork(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/enrollments/installed":
			close(started)
			<-req.Context().Done()
			return nil, req.Context().Err()
		case "/api/enrollments/cancel":
			cancellations++
			return response(200, struct{}{})
		}
		return nil, errors.New("unexpected")
	})
	first := New(deps)
	go func() {
		_, err := first.Run(old, input, nil)
		joined <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first confirmation not sent")
	}
	deps.Network = fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/enrollments/installed" {
			t.Fatal(req.URL)
		}
		stop()
		if err := <-joined; !errors.Is(err, context.Canceled) {
			t.Fatalf("old caller: %v", err)
		}
		return response(200, struct{}{})
	})
	_, err := New(deps).Run(t.Context(), input, nil)
	saved, readErr := store.Load()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err != nil || cancellations != 0 || saved.HasPendingInstallation(input.URL) || len(saved.Profiles) != len(prior().Profiles)+1 {
		t.Fatalf("old caller stole the installation: cancelled=%d err=%v", cancellations, err)
	}
}

func TestConfirmationDeadlinePreservesClaim(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/enrollments/installed" {
			t.Fatal(req.URL)
		}
		cancel(context.DeadlineExceeded)
		return nil, req.Context().Err()
	})})
	_, err := service.Run(ctx, Request{URL: p.RelayURL, Operation: AddProfile}, nil)
	if _, ok := errors.AsType[*InterruptedInstallation](err); !ok {
		t.Fatalf("missing interrupted installation: %v", err)
	}
	after, err := store.Load()
	if err != nil || !unchangedAfterResume(p, after.installationFor(p.RelayURL)) {
		t.Fatalf("deadline discarded approval: %v", err)
	}
}

func TestRestartRequiresTheDisplayedAttemptAndRediscoversConsole(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	input := Request{URL: p.RelayURL, Operation: AddProfile, DeviceName: "Laptop"}
	var cancels, discoveries, claims int
	deps := Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/enrollments/installed":
			return response(http.StatusNotFound, struct{}{})
		case "/.well-known/windshare":
			discoveries++
			return response(200, discovery{Version: 1, RelayURL: p.RelayURL, ConsoleURL: p.RelayURL + "/new", Access: "restricted"})
		case "/api/enrollments/cancel":
			cancels++
			return response(200, struct{}{})
		case "/new/api/enrollments":
			return enrollmentReply(p.RelayURL, time.Now())
		case "/new/api/enrollments/claim":
			claims++
			return response(200, credentialResponse{ID: "replacement", AccessKey: "new-key"})
		case "/new/api/enrollments/installed":
			return response(200, struct{}{})
		}
		t.Fatal(req.URL)
		return nil, nil
	})}
	failed := func() string {
		_, err := New(deps).Run(t.Context(), input, nil)
		interrupted, ok := errors.AsType[*InterruptedInstallation](err)
		if !ok || interrupted.Attempt == "" {
			t.Fatalf("missing restart action: %v", err)
		}
		return interrupted.Attempt
	}
	previous := failed()
	current := failed()
	input.Installation = InstallationDecision{Action: RestartInstallation, Attempt: previous}
	if _, err := New(deps).Run(t.Context(), input, nil); !errors.Is(err, ErrSetupSuperseded) || cancels != 0 || discoveries != 0 {
		t.Fatalf("stale restart affected a newer attempt: %v", err)
	}
	input.Installation.Attempt = current
	result, err := New(deps).Run(t.Context(), input, nil)
	if err != nil || result.CredentialID != "replacement" || cancels != 1 || discoveries != 1 || claims != 1 {
		t.Fatalf("restart failed: discoveries=%d cancellations=%d claims=%d err=%v", discoveries, cancels, claims, err)
	}
}

func TestRestartPreservesInstallationUntilConsentAndRevisionMatch(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	input := Request{URL: p.RelayURL, Operation: AddProfile, DeviceName: "Laptop", Installation: InstallationDecision{Action: RestartInstallation, Attempt: p.attempt()}}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatalf("premature console request: %s", req.URL)
		}
		return response(200, discovery{Version: 1, RelayURL: p.RelayURL, ConsoleURL: "https://new.example", Access: "restricted"})
	})})
	check := func(want error) {
		t.Helper()
		if _, err := service.Run(t.Context(), input, nil); !errors.Is(err, want) {
			t.Fatalf("restart: got %v, want %v", err, want)
		}
		saved, err := store.Load()
		if err != nil || !p.owns(saved.installationFor(p.RelayURL)) || len(saved.revocations) != 0 {
			t.Fatalf("lost the interrupted installation: %v", err)
		}
	}
	check(ErrConsoleConfirmation)
	input.ConfirmConsole = func(context.Context, ConsoleConfirmation) error {
		return store.Settings.Replace(prior().Config)
	}
	check(ErrSettingsChanged)
}
