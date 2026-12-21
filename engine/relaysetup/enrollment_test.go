package relaysetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"
)

func enrollmentReply(relay string, now time.Time) (*http.Response, error) {
	return response(http.StatusCreated, enrollmentResponse{
		ID: "enrollment", UserCode: "ABCD-EFGH", VerificationURL: relay + "/?code=ABCD-EFGH",
		ExpiresAt: now.Add(time.Minute).UnixMilli(), IntervalMS: minimumPollIntervalMS,
	})
}

func TestApprovalLimitKeepsPollingTheSamePairing(t *testing.T) {
	now := time.Unix(100, 0)
	store := &memoryStore{saved: pendingCredential(now)}
	pending := store.saved.onlyPairing()
	pending.phase = awaiting{Enrollment: pending.enrollment()}
	limits := []ApprovalLimit{ApprovalAccountFull, ApprovalAccountFull, ApprovalNodeFull}
	var notices []ApprovalLimit
	var waits, claims int
	service := New(Dependencies{Store: store, Now: func() time.Time { return now },
		Wait: func(_ context.Context, delay time.Duration) error {
			waits++
			now = now.Add(delay)
			return nil
		},
		Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/enrollments/claim":
				claims++
				if claims <= len(limits) {
					return response(http.StatusAccepted, map[string]any{
						"error": codeAuthorizationPending, "last_approval_limit": limits[claims-1], "retry_after_ms": 5000,
					})
				}
				return response(http.StatusOK, credentialResponse{ID: "issued", AccessKey: "key", Role: "owner"})
			case "/api/enrollments/installed":
				return response(http.StatusOK, struct{}{})
			default:
				t.Fatal(r.URL.Path)
				return nil, nil
			}
		})})
	result, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, func(event Progress) {
		if event.ApprovalLimitNotice != "" {
			if event.EnrollmentID != pending.enrollment().ID {
				t.Fatal("pairing changed while awaiting approval")
			}
			notices = append(notices, event.ApprovalLimitNotice)
		}
	})
	if err != nil || result.CredentialID != "issued" || waits != len(limits) || !slices.Equal(notices, []ApprovalLimit{ApprovalAccountFull, ApprovalNodeFull}) {
		t.Fatalf("credential=%q notices=%v waits=%d err=%v", result.CredentialID, notices, waits, err)
	}
}

func TestInstallationCapacityPausesAndResumesWithoutAnotherClaim(t *testing.T) {
	for _, tc := range []struct {
		code  string
		cause error
	}{
		{codeAccountCredentialCapacity, ErrAccountCredentialCapacity},
		{codeCredentialCapacity, ErrCredentialCapacity},
	} {
		t.Run(tc.code, func(t *testing.T) {
			now := time.Unix(100, 0)
			store := &memoryStore{saved: pendingCredential(now)}
			req := Request{URL: store.saved.onlyPairing().RelayURL, Operation: AddProfile}
			attempts := 0
			service := New(Dependencies{Store: store, Now: func() time.Time { return now },
				Wait: func(context.Context, time.Duration) error { t.Fatal("installation must pause"); return nil },
				Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != "/api/enrollments/installed" {
						t.Fatal(r.URL.Path)
					}
					attempts++
					if attempts == 1 {
						return response(http.StatusTooManyRequests, apiFailure{ErrorCode: tc.code})
					}
					return response(http.StatusOK, struct{}{})
				})})
			_, err := service.Run(t.Context(), req, nil)
			if !errors.Is(err, tc.cause) || setupRecovery(t, err).Action != RecoveryContinue || store.saved.onlyPairing() == nil {
				t.Fatalf("expected a resumable installation, got %v", err)
			}
			if result, err := service.Run(t.Context(), req, nil); err != nil || attempts != 2 || result.CredentialID != "credential" {
				t.Fatalf("resume attempts=%d err=%v", attempts, err)
			}
		})
	}
}

func TestOverlappingEnrollmentRequests(t *testing.T) {
	const relay = "https://relay.example"
	now := time.Unix(100, 0)
	offline := errors.New("dial failed")
	request := Request{URL: relay, Operation: AddProfile, DeviceName: "Desktop"}
	for _, tc := range []struct {
		name               string
		retryErr, firstErr error
		winner             ApprovalSource
	}{
		{"retry cannot connect", offline, nil, ApprovalNew},
		{"retry reports expiry before an enrollment exists", ErrExpired, nil, ApprovalNew},
		{"retry finishes first", nil, ErrSetupSuperseded, ApprovalResumed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memoryStore{}
			var sources []ApprovalSource
			progress := func(p Progress) {
				if p.Approval != nil {
					sources = append(sources, p.Approval.Source)
				}
			}
			requests, claims, confirmations := 0, 0, 0
			deps := Dependencies{Store: store, Now: func() time.Time { return now }}
			deps.Network.client = fakeHTTP(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/.well-known/windshare":
					return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay})
				case "/api/enrollments":
					requests++
					if requests == 1 {
						// Run the other client inside the first POST to control the interleaving without timers.
						if _, err := New(deps).Run(t.Context(), request, progress); !errors.Is(err, tc.retryErr) {
							t.Fatalf("retry: %v", err)
						}
					} else if tc.retryErr == offline {
						return nil, &unsentError{offline}
					} else if tc.retryErr == ErrExpired {
						return response(http.StatusGone, map[string]string{"error": codeExpiredToken})
					}
					return enrollmentReply(relay, now)
				case "/api/enrollments/claim":
					claims++
					return response(http.StatusOK, credentialResponse{ID: "credential", AccessKey: "key"})
				case "/api/enrollments/installed":
					confirmations++
					return response(http.StatusOK, struct{}{})
				default:
					t.Fatal(r.URL)
					return nil, nil
				}
			})
			if _, err := New(deps).Run(t.Context(), request, progress); !errors.Is(err, tc.firstErr) {
				t.Fatalf("first request: %v", err)
			}
			if requests != 2 || claims != 1 || confirmations != 1 || !slices.Equal(sources, []ApprovalSource{tc.winner}) {
				t.Fatalf("requests=%d claims=%d confirmations=%d approvals=%v", requests, claims, confirmations, sources)
			}
			if store.saved.onlyPairing() != nil || len(store.saved.Profiles) != 1 || store.saved.Profiles[0].AccessKey != "key" {
				t.Fatal("pairing did not commit the issued credential")
			}
		})
	}
}

func TestConcurrentInstallationAcknowledgementsCommitOnce(t *testing.T) {
	now := time.Unix(100, 0)
	store := &memoryStore{saved: pendingCredential(now)}
	request := Request{URL: store.saved.onlyPairing().RelayURL, Operation: AddProfile}
	deps := Dependencies{Store: store, Now: func() time.Time { return now }}
	confirmations, installs := 0, 0
	progress := func(p Progress) {
		if p.Stage == "installed" {
			installs++
		}
	}
	deps.Network.client = fakeHTTP(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/enrollments/installed" {
			t.Fatal(r.URL)
		}
		confirmations++
		if confirmations == 1 {
			// A lost acknowledgement must be recoverable before the original caller returns.
			if _, err := New(deps).Run(t.Context(), request, progress); err != nil {
				t.Fatal(err)
			}
		}
		return response(http.StatusOK, struct{}{})
	})
	_, err := New(deps).Run(t.Context(), request, progress)
	if !errors.Is(err, ErrSetupSuperseded) || installs != 1 || store.saved.onlyPairing() != nil || len(store.saved.Profiles) != len(prior().Profiles)+1 {
		t.Fatalf("confirmations=%d installs=%d err=%v", confirmations, installs, err)
	}
}

func TestLateEnrollmentCannotReviveCancelledRequest(t *testing.T) {
	now := time.Unix(100, 0)
	for _, replace := range []bool{false, true} {
		saved := prior()
		pending := expiredPending(now).withPhase(requesting{})
		saved.seedPairing(pending)
		store := &memoryStore{saved: saved}
		deps := Dependencies{Store: store, Now: func() time.Time { return now }}
		deps.Network.client = fakeHTTP(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/enrollments" {
				t.Fatal(r.URL)
			}
			if err := New(deps).Cancel(t.Context(), pending.RelayURL); err != nil {
				t.Fatal(err)
			}
			if replace {
				replacement := *pending
				replacement.OperationID = "replacement"
				store.saved.seedPairing(&replacement)
			}
			return enrollmentReply(pending.RelayURL, now)
		})
		_, err := New(deps).Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
		if !errors.Is(err, ErrSetupSuperseded) {
			t.Fatal("late response accepted", err)
		}
		current := store.saved.onlyPairing()
		if replace {
			if current == nil || current.OperationID != "replacement" || current.enrollment().ID != "" {
				t.Fatal("late response advanced a new pairing at the same address")
			}
		} else if current != nil {
			t.Fatal("late response restored the cancelled pairing")
		}
	}
}

func findLogRecord(t *testing.T, raw []byte, message string) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for decoder.More() {
		var record map[string]any
		if err := decoder.Decode(&record); err != nil {
			t.Fatalf("decode log record: %v (%q)", err, string(raw))
		}
		if record["msg"] == message {
			return record
		}
	}
	t.Fatalf("missing log record %q in %q", message, string(raw))
	return nil
}

func TestInitialEnrollmentPreCreationRefusalReleasesPendingSetup(t *testing.T) {
	const relay = "https://relay.example"
	const otherRelay = "https://other.example"
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		name           string
		status         int
		code           string
		wantProxyError bool
	}{
		{"invalid proxy source", http.StatusBadRequest, codeInvalidProxySource, true},
		{"slow down", http.StatusTooManyRequests, codeSlowDown, false},
		{"invalid name", http.StatusBadRequest, codeInvalidName, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, followUp := range []string{"other relay", "same relay access key"} {
				t.Run(followUp, func(t *testing.T) {
					var logs bytes.Buffer
					store := &memoryStore{saved: pendingCredential(now)}
					sibling := store.saved.onlyPairing()
					service := New(Dependencies{
						Store: store,
						Now:   func() time.Time { return now },
						Log:   slog.New(slog.NewJSONHandler(&logs, nil)),
						Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
							switch {
							case r.URL.Path == "/.well-known/windshare" && r.URL.Host == "relay.example":
								return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay})
							case r.URL.Path == "/.well-known/windshare" && r.URL.Host == "other.example":
								return response(http.StatusOK, discovery{Version: 1, Access: "open", RelayURL: otherRelay})
							case r.URL.Path == "/api/enrollments":
								return response(tc.status, map[string]any{"error": tc.code, "retry_after_ms": 5000})
							default:
								t.Fatalf("unexpected request %s %s", r.Method, r.URL)
								return nil, nil
							}
						}),
					})
					_, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile, DeviceName: "Desktop"}, nil)
					if err == nil {
						t.Fatal("expected enrollment refusal")
					}
					if tc.wantProxyError && !errors.Is(err, ErrInvalidProxySource) {
						t.Fatalf("Run error = %v, want ErrInvalidProxySource", err)
					}
					apiErr, ok := errors.AsType[*apiFailure](err)
					if !ok || apiErr.ErrorCode != tc.code {
						t.Fatalf("Run error = %v, want apiFailure code %q", err, tc.code)
					}
					if recovery := setupRecovery(t, err); recovery.Action != RecoveryRestart {
						t.Fatalf("recovery = %+v, want %s", recovery, RecoveryRestart)
					}
					if store.saved.PendingFor(relay) != nil {
						t.Fatalf("pending setup remained after %s", tc.code)
					}
					if other := store.saved.PendingFor(sibling.RelayURL); other == nil || other.receipt() != sibling.receipt() || other.credential() != sibling.credential() {
						t.Fatal("refusal changed an unrelated relay installation")
					}
					record := findLogRecord(t, logs.Bytes(), "relay_enrollment_released")
					if record["disposition"] != releaseDispositionRejectedBeforeCreation ||
						record["error_code"] != tc.code || record["released"] != true {
						t.Fatalf("unexpected release log record: %v", record)
					}

					next := Request{URL: otherRelay, Operation: AddProfile}
					if followUp == "same relay access key" {
						next = Request{URL: relay, Operation: AddProfile, AccessKey: "manual-key"}
					}
					if _, err := service.Run(t.Context(), next, nil); err != nil {
						t.Fatalf("follow-up %s blocked after %s: %v", followUp, tc.code, err)
					}
				})
			}
		})
	}
}

func TestInitialEnrollmentInvalidNameAllowsRetryWithUpdatedDeviceName(t *testing.T) {
	const relay = "https://relay.example"
	now := time.Unix(100, 0)
	store := &memoryStore{saved: prior()}
	var seenNames []string
	service := New(Dependencies{
		Store: store,
		Now:   func() time.Time { return now },
		Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/.well-known/windshare":
				return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay})
			case "/api/enrollments":
				var payload struct {
					DeviceName string `json:"device_name"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				seenNames = append(seenNames, payload.DeviceName)
				if payload.DeviceName == "RejectedByPolicy" {
					return response(http.StatusBadRequest, map[string]string{"error": codeInvalidName})
				}
				return enrollmentReply(relay, now)
			case "/api/enrollments/claim":
				return response(http.StatusOK, credentialResponse{ID: "credential", AccessKey: "device-key"})
			case "/api/enrollments/installed":
				return response(http.StatusOK, struct{}{})
			default:
				t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				return nil, nil
			}
		}),
	})
	_, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile, DeviceName: "RejectedByPolicy"}, nil)
	if err == nil || setupRecovery(t, err).Action != RecoveryRestart || store.saved.PendingFor(relay) != nil {
		t.Fatalf("initial invalid_name = %v, pending = %+v", err, store.saved.PendingFor(relay))
	}
	result, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile, DeviceName: "AcceptedName"}, nil)
	if err != nil || result.CredentialID != "credential" {
		t.Fatalf("retry with updated name = (%+v, %v)", result, err)
	}
	if !slices.Equal(seenNames, []string{"RejectedByPolicy", "AcceptedName"}) {
		t.Fatalf("submitted device names = %v, want [RejectedByPolicy AcceptedName]", seenNames)
	}
}

func TestInitialEnrollmentUncertainFailurePreservesPendingSetup(t *testing.T) {
	const relay = "https://relay.example"
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		name   string
		status int
		body   map[string]any
	}{
		{"503 temporarily unavailable", http.StatusServiceUnavailable, map[string]any{"error": codeTemporarilyUnavailable, "retry_after_ms": 5000}},
		{"503 carrying slow_down code", http.StatusServiceUnavailable, map[string]any{"error": codeSlowDown, "retry_after_ms": 5000}},
		{"400 uncontracted refusal", http.StatusBadRequest, map[string]any{"error": "invalid_request"}},
		{"302 carrying slow_down", http.StatusFound, map[string]any{"error": codeSlowDown}},
		{"400 carrying slow_down", http.StatusBadRequest, map[string]any{"error": codeSlowDown}},
		{"429 carrying invalid_name", http.StatusTooManyRequests, map[string]any{"error": codeInvalidName}},
		{"403 carrying invalid_proxy_source", http.StatusForbidden, map[string]any{"error": codeInvalidProxySource}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memoryStore{saved: prior()}
			service := New(Dependencies{
				Store: store,
				Now:   func() time.Time { return now },
				Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/.well-known/windshare":
						return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay})
					case "/api/enrollments":
						return response(tc.status, tc.body)
					default:
						t.Fatalf("unexpected request %s %s", r.Method, r.URL)
						return nil, nil
					}
				}),
			})
			_, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile, DeviceName: "Desktop"}, nil)
			if err == nil {
				t.Fatal("expected enrollment failure")
			}
			if recovery := setupRecovery(t, err); recovery.Action != RecoveryContinue {
				t.Fatalf("recovery = %+v, want %s", recovery, RecoveryContinue)
			}
			if store.saved.PendingFor(relay) == nil {
				t.Fatal("pending setup was discarded on uncertain failure")
			}
		})
	}
}

func TestResumedAndConcurrentEnrollmentRefusalsPreservePendingSetup(t *testing.T) {
	const relay = "https://relay.example"
	now := time.Unix(100, 0)

	t.Run("resumed attempt ignores pre-creation refusal", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			code   string
		}{
			{"slow down after ambiguous initial attempt", http.StatusTooManyRequests, codeSlowDown},
			{"invalid proxy source after ambiguous initial attempt", http.StatusBadRequest, codeInvalidProxySource},
		} {
			t.Run(tc.name, func(t *testing.T) {
				saved := prior()
				pending := expiredPending(now).withPhase(requesting{})
				pending.RelayURL, pending.ConsoleURL = relay, relay
				saved.seedPairing(pending)
				store := &memoryStore{saved: saved}
				service := New(Dependencies{
					Store: store,
					Now:   func() time.Time { return now },
					Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
						if r.URL.Path != "/api/enrollments" {
							t.Fatalf("unexpected request %s %s", r.Method, r.URL)
						}
						return response(tc.status, map[string]any{"error": tc.code, "retry_after_ms": 5000})
					}),
				})
				_, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile, DeviceName: "Desktop"}, nil)
				if err == nil || setupRecovery(t, err).Action != RecoveryContinue {
					t.Fatalf("resumed failure = %v, want %s", err, RecoveryContinue)
				}
				active := store.saved.PendingFor(relay)
				if active == nil || active.OperationID != pending.OperationID || active.ResumeCount != 1 {
					t.Fatal("resumed attempt lost the acquired pairing")
				}
				if _, ok := active.phase.(requesting); !ok {
					t.Fatalf("refused retry advanced to %T", active.phase)
				}
			})
		}
	})

	t.Run("initial pre-creation refusal cannot discard adopted concurrent retry", func(t *testing.T) {
		var logs bytes.Buffer
		store := &memoryStore{saved: prior()}
		request := Request{URL: relay, Operation: AddProfile, DeviceName: "Desktop"}
		lost := errors.New("response lost")
		var operationID string
		service := New(Dependencies{
			Store: store,
			Now:   func() time.Time { return now },
			Log:   slog.New(slog.NewJSONHandler(&logs, nil)),
			Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/.well-known/windshare" {
					return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay})
				}
				if r.URL.Path != "/api/enrollments" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				operationID = store.saved.PendingFor(relay).OperationID
				// A second process adopts and retries while the first POST is still in flight.
				second := New(Dependencies{
					Store: store,
					Now:   func() time.Time { return now },
					Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path != "/api/enrollments" {
							t.Fatalf("unexpected retry request %s", req.URL)
						}
						return nil, lost
					}),
				})
				if _, err := second.Run(t.Context(), request, nil); !errors.Is(err, lost) {
					t.Fatalf("concurrent retry error = %v, want %v", err, lost)
				}
				return response(http.StatusBadRequest, map[string]string{"error": codeInvalidProxySource})
			}),
		})
		_, err := service.Run(t.Context(), request, nil)
		if !errors.Is(err, ErrInvalidProxySource) || setupRecovery(t, err).Action != RecoveryContinue {
			t.Fatalf("initial failure = %v, want ErrInvalidProxySource with %s", err, RecoveryContinue)
		}
		if active := store.saved.PendingFor(relay); active == nil || active.OperationID != operationID || active.ResumeCount != 1 {
			t.Fatal("initial refusal discarded the concurrent acquisition")
		}
		record := findLogRecord(t, logs.Bytes(), "relay_enrollment_released")
		if record["disposition"] != releaseDispositionRejectedBeforeCreation || record["released"] != false {
			t.Fatalf("unexpected release log record: %v", record)
		}
	})
}
