package relaysetup

import (
	"errors"
	"net/http"
	"net/http/httptrace"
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
			deps.HTTP = fakeHTTP(func(r *http.Request) (*http.Response, error) {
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
						httptrace.ContextClientTrace(r.Context()).GetConn("relay.example:443")
						return nil, offline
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
			if store.saved.Pending != nil || len(store.saved.Profiles) != 1 || store.saved.Profiles[0].AccessKey != "key" {
				t.Fatal("pairing did not commit the issued credential")
			}
		})
	}
}

func TestConcurrentInstallationAcknowledgementsCommitOnce(t *testing.T) {
	now := time.Unix(100, 0)
	store := &memoryStore{saved: pendingCredential(now)}
	request := Request{URL: store.saved.Pending.RelayURL, Operation: AddProfile}
	deps := Dependencies{Store: store, Now: func() time.Time { return now }}
	confirmations, installs := 0, 0
	progress := func(p Progress) {
		if p.Stage == "installed" {
			installs++
		}
	}
	deps.HTTP = fakeHTTP(func(r *http.Request) (*http.Response, error) {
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
	if !errors.Is(err, ErrSetupSuperseded) || installs != 1 || store.saved.Pending != nil || len(store.saved.Profiles) != len(prior().Profiles)+1 {
		t.Fatalf("confirmations=%d installs=%d err=%v", confirmations, installs, err)
	}
}

func TestLateEnrollmentCannotReviveCancelledRequest(t *testing.T) {
	now := time.Unix(100, 0)
	for _, replace := range []bool{false, true} {
		saved := prior()
		pending := expiredPending(now).withPhase(requesting{})
		saved.Pending = pending
		store := &memoryStore{saved: saved}
		deps := Dependencies{Store: store, Now: func() time.Time { return now }}
		deps.HTTP = fakeHTTP(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/enrollments" {
				t.Fatal(r.URL)
			}
			if err := New(deps).Cancel(t.Context(), pending.RelayURL); err != nil {
				t.Fatal(err)
			}
			if replace {
				replacement := *pending
				replacement.OperationID = "replacement"
				store.saved.Pending = &replacement
			}
			return enrollmentReply(pending.RelayURL, now)
		})
		_, err := New(deps).Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
		if !errors.Is(err, ErrSetupSuperseded) {
			t.Fatal("late response accepted", err)
		}
		current := store.saved.Pending
		if replace {
			if current == nil || current.OperationID != "replacement" || current.enrollment().ID != "" {
				t.Fatal("late response advanced a new pairing at the same address")
			}
		} else if current != nil {
			t.Fatal("late response restored the cancelled pairing")
		}
	}
}
