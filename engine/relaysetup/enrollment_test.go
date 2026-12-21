package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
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
	store := &memoryStore{saved: prior()}
	pending := approvalFixture(now)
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
	result, err := service.finishApproval(t.Context(), pending, nil, func(event Progress) {
		if event.ApprovalLimitNotice != "" {
			if event.EnrollmentID != pending.Enrollment.ID {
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
			req := Request{URL: store.saved.onlyInstallation().RelayURL, Operation: AddProfile}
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
			if !errors.Is(err, tc.cause) || store.saved.onlyInstallation() == nil {
				t.Fatalf("expected a resumable installation, got %v", err)
			}
			if result, err := service.Run(t.Context(), req, nil); err != nil || attempts != 2 || result.CredentialID != "credential" {
				t.Fatalf("resume attempts=%d err=%v", attempts, err)
			}
		})
	}
}

func TestConcurrentInstallationAcknowledgementsCommitOnce(t *testing.T) {
	now := time.Unix(100, 0)
	store := &memoryStore{saved: pendingCredential(now)}
	request := Request{URL: store.saved.onlyInstallation().RelayURL, Operation: AddProfile}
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
	if !errors.Is(err, ErrSetupSuperseded) || installs != 1 || store.saved.onlyInstallation() != nil || len(store.saved.Profiles) != len(prior().Profiles)+1 {
		t.Fatalf("confirmations=%d installs=%d err=%v", confirmations, installs, err)
	}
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
					store := &memoryStore{saved: pendingCredential(now)}
					sibling := store.saved.onlyInstallation()
					service := New(Dependencies{
						Store: store,
						Now:   func() time.Time { return now },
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
					if store.saved.installationFor(relay) != nil {
						t.Fatalf("pending setup remained after %s", tc.code)
					}
					if other := store.saved.installationFor(sibling.RelayURL); !reflect.DeepEqual(other, sibling) {
						t.Fatal("refusal changed an unrelated relay installation")
					}
					next := Request{URL: otherRelay, Operation: AddProfile}
					if followUp == "same relay access key" {
						next.URL = relay
						next.AccessKey = "manual"
					}
					if _, err := service.Run(t.Context(), next, nil); err != nil {
						t.Fatal(err)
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
	if err == nil || store.saved.installationFor(relay) != nil {
		t.Fatalf("initial invalid_name = %v, pending = %+v", err, store.saved.installationFor(relay))
	}
	result, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile, DeviceName: "AcceptedName"}, nil)
	if err != nil || result.CredentialID != "credential" {
		t.Fatalf("retry with updated name = (%+v, %v)", result, err)
	}
	if !slices.Equal(seenNames, []string{"RejectedByPolicy", "AcceptedName"}) {
		t.Fatalf("submitted device names = %v, want [RejectedByPolicy AcceptedName]", seenNames)
	}
}

func TestUncertainEnrollmentResponseLeavesNoRecord(t *testing.T) {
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
			if store.saved.installationFor(relay) != nil {
				t.Fatal("browser request survived the failed operation")
			}
		})
	}
}
