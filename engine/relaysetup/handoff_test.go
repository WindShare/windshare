package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/internal/task"
)

func TestPreviousCallerCannotAbandonResumedInstallation(t *testing.T) {
	p := pendingCredential(time.Now()).onlyInstallation()
	store := setupFile(t, p)
	input := Request{URL: p.RelayURL, Operation: AddProfile, DeviceName: "Laptop"}
	old, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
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
		stop(task.ErrUserCancelled)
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

func TestInterruptionDuringClaimHandoff(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rejection error
	}{
		{"caller stopped", nil},
		{"import before shutdown", ErrSettingsChanged},
		{"guest selected", errGuestSelected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := approvalFixture(time.Now())
			pending.GuestAvailable = true
			store := &memoryStore{saved: prior()}
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			var guest func() bool
			var dismissed bool
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/enrollments/cancel":
					dismissed = true
					return response(http.StatusOK, struct{}{})
				case "/api/enrollments/claim":
					// The relay replied just as the caller stopped waiting.
					switch tc.rejection {
					case ErrSettingsChanged:
						store.saved.importID = "new-import"
						interrupt()
					case errGuestSelected:
						if guest == nil || !guest() {
							t.Fatal("guest selection was unavailable")
						}
					default:
						interrupt()
					}
					return response(http.StatusOK, credentialResponse{ID: "device", AccessKey: "fixture-key"})
				default:
					t.Fatal("interrupted claim must not activate", req.URL)
					return nil, nil
				}
			})})
			_, err := service.finishApproval(ctx, pending, nil, func(p Progress) {
				if p.Approval != nil {
					guest = p.Approval.ConnectAsGuest
				}
			})
			claimed := store.saved.installationFor(pending.RelayURL)
			if tc.rejection != nil {
				if !errors.Is(err, tc.rejection) || claimed != nil || !dismissed {
					t.Fatalf("superseded claim survived: dismissed=%v err=%v", dismissed, err)
				}
			} else if _, ok := errors.AsType[*InterruptedInstallation](err); !ok || claimed == nil || claimed.Credential.ID != "device" || dismissed {
				t.Fatalf("interruption lost the claim: dismissed=%v err=%v", dismissed, err)
			}
		})
	}
}

func TestInterruptedConfirmationPreservesClaim(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, task.ErrCancelled, task.ErrShareStopped} {
		t.Run(cause.Error(), func(t *testing.T) {
			store := &memoryStore{saved: pendingCredential(time.Now())}
			p := store.saved.onlyInstallation()
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/api/enrollments/installed" {
					t.Fatal(req.URL)
				}
				cancel(cause)
				return nil, req.Context().Err()
			})})
			_, err := service.Run(ctx, Request{URL: p.RelayURL, Operation: AddProfile}, nil)
			if _, ok := errors.AsType[*InterruptedInstallation](err); !ok {
				t.Fatalf("missing interrupted installation: %v", err)
			}
			if !unchangedAfterResume(p, store.saved.installationFor(p.RelayURL)) || len(store.saved.revocations) != 0 {
				t.Fatal("interruption discarded approval")
			}
		})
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
