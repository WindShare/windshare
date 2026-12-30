package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestEnrollmentDoesNotWaitForHistoricalRevocation(t *testing.T) {
	for _, caller := range []string{"desktop", "cli"} {
		t.Run(caller, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := pendingCredential(time.Now()).onlyInstallation()
				old.EnrollmentID = "old-enrollment"
				store := setupFile(t, old)
				queueRevocation(t, store, old)
				start := time.Now()
				var enrolled, prompted time.Duration
				var approved bool
				cancelling := make(chan struct{})
				service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/.well-known/windshare":
						return response(200, discovery{Version: 1, RelayURL: old.RelayURL, ConsoleURL: old.RelayURL, Access: "restricted"})
					case "/api/enrollments/cancel":
						var body map[string]string
						if json.NewDecoder(req.Body).Decode(&body) != nil || body["enrollment_id"] != old.EnrollmentID {
							t.Error("cleanup targeted the new pairing")
						}
						close(cancelling)
						<-req.Context().Done()
						return nil, req.Context().Err()
					case "/api/enrollments":
						enrolled = time.Since(start)
						return enrollmentReply(old.RelayURL, time.Now())
					case "/api/enrollments/claim":
						return response(200, credentialResponse{ID: "new-device", AccessKey: "new-key"})
					case "/api/enrollments/installed":
						return response(200, struct{}{})
					}
					t.Fatalf("unexpected request %s", req.URL)
					return nil, nil
				})})
				run := service.Commit
				if caller == "cli" {
					run = service.Run
				}
				result, err := run(t.Context(), Request{URL: old.RelayURL, DeviceName: "Laptop", Operation: AddProfile}, func(event Progress) {
					if event.Approval != nil {
						approved = true
						prompted = time.Since(start)
						// Keep the old request stalled throughout activation. Waiting
						// here also excludes local lock contention from the fake clock.
						<-cancelling
					}
				})
				if err != nil || !approved || result.CredentialID != "new-device" || result.Revocations != RevocationDeferred ||
					len(result.RevocationRefs) != 1 || result.RevocationRefs[0] != RevocationRef(revocationPrefix+old.OperationID) {
					t.Fatalf("new pairing: result=%+v approval=%t err=%v", result, approved, err)
				}
				if elapsed := time.Since(start); elapsed != 0 {
					t.Fatalf("blocked on old cancellation: enrollment=%v approval=%v completion=%v", enrolled, prompted, elapsed)
				}
				after, err := store.Load()
				if err != nil || after.revocations[old.OperationID].EnrollmentID != old.EnrollmentID || after.HasPendingInstallation(old.RelayURL) ||
					after.ProfileNumber(old.RelayURL) == 0 || after.Profiles[after.ProfileNumber(old.RelayURL)-1].AccessKey != "new-key" {
					t.Fatal("lost the pending receipt or the new key", err)
				}
			})
		})
	}
}

func TestRestartActivationRacingRevocation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		limit        string
		cancelStatus int
		wantErr      error
	}{
		{"freed node slot", codeCredentialCapacity, http.StatusOK, nil},
		{"re-pair during abandonment", codeCredentialCapacity, http.StatusOK, nil},
		{"freed account slot", codeAccountCredentialCapacity, http.StatusOK, nil},
		{"still full", codeAccountCredentialCapacity, http.StatusOK, ErrAccountCredentialCapacity},
		{"revocation failed", codeCredentialCapacity, http.StatusServiceUnavailable, ErrCredentialCapacity},
		{"obsolete console", codeCredentialCapacity, 0, ErrCredentialCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := pendingCredential(time.Now()).onlyInstallation()
				old.EnrollmentID = "abandoned"
				if tc.cancelStatus == 0 {
					old.ConsoleURL += "/old"
				}
				store := setupFile(t, old)
				request := Request{URL: old.RelayURL, DeviceName: "Laptop", Operation: AddProfile,
					Installation: InstallationDecision{Action: RestartInstallation, Attempt: old.attempt()}}
				cancelling, full := make(chan struct{}), make(chan struct{})
				var enrollments, claims, activations int
				service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/.well-known/windshare":
						return response(200, discovery{Version: 1, RelayURL: old.RelayURL, ConsoleURL: old.RelayURL, Access: "restricted"})
					case "/api/enrollments":
						enrollments++
						return enrollmentReply(old.RelayURL, time.Now())
					case "/api/enrollments/cancel", "/old/api/enrollments/cancel":
						var body map[string]string
						if json.NewDecoder(r.Body).Decode(&body) != nil || body["enrollment_id"] != old.EnrollmentID ||
							r.URL.String() != old.ConsoleURL+"/api/enrollments/cancel" {
							t.Error("restart cancelled the wrong authorization")
						}
						close(cancelling)
						select {
						case <-full:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
						if tc.cancelStatus == 0 {
							<-r.Context().Done()
							if !errors.Is(r.Context().Err(), context.Canceled) {
								t.Error("an unrelated console timeout held up the capacity result")
							}
							return nil, r.Context().Err()
						}
						return response(tc.cancelStatus, struct{}{})
					case "/api/enrollments/claim":
						claims++
						<-cancelling
						return response(200, credentialResponse{ID: "new", AccessKey: "next-key"})
					case "/api/enrollments/installed":
						activations++
						var body map[string]string
						if json.NewDecoder(r.Body).Decode(&body) != nil || body["enrollment_id"] != "enrollment" {
							t.Error("activation retried a different enrollment")
						}
						if activations == 1 {
							close(full)
						}
						if activations == 1 || tc.wantErr != nil {
							return response(http.StatusTooManyRequests, apiFailure{ErrorCode: tc.limit})
						}
						return response(200, struct{}{})
					}
					return nil, errors.New("unexpected request")
				})})
				if tc.name == "re-pair during abandonment" {
					// The new enrollment must join the in-flight cancellation when
					// the console reports capacity, without sending a second request.
					request.Installation.Action = AbandonInstallation
					request.StartRevocations = func(work RevocationWork) {
						go func() {
							if status := work(t.Context()); status != RevocationClear {
								t.Errorf("cleanup failed: %v", status)
							}
						}()
					}
					if result, err := service.Commit(t.Context(), request, nil); err != nil || result.Revocations != RevocationRunning {
						t.Fatalf("abandonment waited for the console: status=%v err=%v", result.Revocations, err)
					}
					<-cancelling
					request.Installation = InstallationDecision{}
				}
				result, err := service.Run(t.Context(), request, nil)
				after, readErr := store.Load()
				if !errors.Is(err, tc.wantErr) || readErr != nil || enrollments != 1 || claims != 1 {
					t.Fatalf("enrollments=%d claims=%d err=%v read=%v", enrollments, claims, err, readErr)
				}
				deferred := tc.cancelStatus != http.StatusOK
				if (result.Revocations == RevocationDeferred) != deferred || (len(after.revocations) != 0) != deferred ||
					(deferred && activations != 1) || (!deferred && activations != 2) {
					t.Fatalf("activations=%d receipts=%d status=%v", activations, len(after.revocations), result.Revocations)
				}
				if tc.wantErr == nil {
					if result.CredentialID != "new" || after.HasPendingInstallation(old.RelayURL) {
						t.Fatal("failed to use the freed slot")
					}
					return
				}
				pending := after.installationFor(old.RelayURL)
				if pending == nil || pending.Credential.ID != "new" {
					t.Fatal("capacity error lost the new claim")
				}
				request.Installation.Action = AbandonInstallation
				if _, err := service.Run(t.Context(), request, nil); !errors.Is(err, ErrSetupSuperseded) {
					t.Fatal("stale abandonment affected the new pairing", err)
				}
			})
		})
	}
}

func TestResumeRechecksOwnershipAfterSlotRelease(t *testing.T) {
	old := pendingCredential(time.Now()).onlyInstallation()
	current := *old
	current.OperationID, current.EnrollmentID = "replacement", "next"
	current.Credential = credential{ID: "next-device", AccessKey: "next-key"}
	store := setupFile(t, &current)
	queueRevocation(t, store, old)
	full := make(chan struct{})
	activations := 0
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/enrollments/installed":
			activations++
			if activations > 1 {
				return nil, errors.New("obsolete caller retried activation")
			}
			close(full)
			return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeCredentialCapacity})
		case "/api/enrollments/cancel":
			select {
			case <-full:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			// Another client resumes this claim before the old slot is released.
			if _, err := store.Update(t.Context(), func(saved *Snapshot) error {
				next := *saved.installationFor(current.RelayURL)
				next.Generation++
				saved.trackInstallation(&next)
				return nil
			}); err != nil {
				return nil, err
			}
			return response(200, struct{}{})
		}
		return nil, errors.New("resume repeated browser authorization")
	})})
	request := Request{URL: current.RelayURL, Operation: AddProfile,
		Installation: InstallationDecision{Action: ResumeInstallation, Attempt: current.attempt()}}
	_, err := service.Run(t.Context(), request, nil)
	after, readErr := store.Load()
	if !errors.Is(err, ErrSetupSuperseded) || readErr != nil || activations != 1 || len(after.revocations) != 0 ||
		!after.HasPendingInstallation(current.RelayURL) || after.installationFor(current.RelayURL).Generation != current.Generation+2 {
		t.Fatalf("activation attempts=%d err=%v read=%v", activations, err, readErr)
	}
}
