package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestPollingDeadlinesInterruptRequestsAndWaits(t *testing.T) {
	for _, tc := range []struct {
		name          string
		awaitApproval bool
		stalled       bool
		cancel        bool
		wantDuration  time.Duration
		wantErr       error
	}{
		{"approval expires during request", true, true, false, 13 * time.Second, ErrExpired},
		{"approval expires during backoff", true, false, false, 13 * time.Second, ErrExpired},
		{"installation stalls after slow failure", false, true, false, 30 * time.Second, nil},
		{"installation cannot retry before server hint", false, false, false, 30 * time.Second, nil},
		{"cancel during request", false, true, true, 26 * time.Second, context.Canceled},
		{"cancel during backoff", true, false, true, 7 * time.Second, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				store := &memoryStore{saved: pendingCredential(start)}
				pending := store.saved.onlyPairing()
				if tc.awaitApproval {
					pending.phase = awaiting{Enrollment: pending.enrollment()}
					setExpiry(pending, start.Add(13*time.Second).UnixMilli())
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					time.AfterFunc(tc.wantDuration, cancel)
				}
				var requests []time.Duration
				network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
					requests = append(requests, time.Since(start))
					if !tc.stalled {
						if len(requests) > 1 {
							t.Fatal("retried before server allowed", requests)
						}
						return response(http.StatusServiceUnavailable, apiFailure{RetryMS: 90_000})
					}
					if !tc.awaitApproval && len(requests) == 1 {
						time.Sleep(19 * time.Second)
						return nil, proxyRejection(http.StatusServiceUnavailable)
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				service := New(Dependencies{Store: store, Network: network})
				_, err := service.Run(ctx, Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
				if time.Since(start) != tc.wantDuration || err == nil {
					t.Fatalf("elapsed=%v requests=%v err=%v", time.Since(start), requests, err)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatal(err)
				}
				if tc.wantErr == ErrExpired {
					if store.saved.onlyPairing() != nil || setupRecovery(t, err).Action != RecoveryRestart {
						t.Fatal("expired approval still blocks new pairings")
					}
					return
				}
				if !unchangedAfterResume(pending, store.saved.onlyPairing()) || setupRecovery(t, err).Action != RecoveryContinue {
					t.Fatal("interrupting polling discarded the checkpoint")
				}
				if !tc.awaitApproval && tc.stalled {
					if !slices.Equal(requests, []time.Duration{0, 24 * time.Second}) || (!tc.cancel && !ConnectionProblemOf(err).IsProxy()) {
						t.Fatal("lost timing or cause of original outage", requests, err)
					}
				}
			})
		})
	}
}

func TestApprovalRespectsLongServerBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		store := &memoryStore{saved: pendingCredential(start)}
		pending := store.saved.onlyPairing()
		pending.phase = awaiting{Enrollment: pending.enrollment()}
		var claims []time.Duration
		network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/enrollments/installed" {
				return response(http.StatusOK, struct{}{})
			}
			claims = append(claims, time.Since(start))
			switch len(claims) {
			case 1:
				return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeSlowDown, RetryMS: 42_000})
			case 2:
				return response(http.StatusAccepted, apiFailure{ErrorCode: codeAuthorizationPending, RetryMS: 1_000})
			}
			return response(http.StatusOK, credentialResponse{ID: "credential", AccessKey: "paired"})
		})
		service := New(Dependencies{Store: store, Network: network})
		_, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, func(p Progress) {
			if p.PollingChange != "" {
				t.Error("normal polling reported a network outage", p.PollingChange)
			}
		})
		if err != nil || !slices.Equal(claims, []time.Duration{0, 42 * time.Second, 47 * time.Second}) {
			t.Fatal(err, claims)
		}
	})
}

func TestSuccessfulProtocolResponseResetsInstallationOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		store := &memoryStore{saved: pendingCredential(start)}
		pending := store.saved.onlyPairing()
		var changes []PollingChange
		network := fakeNetwork(func(*http.Request) (*http.Response, error) {
			switch time.Since(start) {
			case 20 * time.Second:
				return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeSlowDown, RetryMS: 7_000})
			case 47 * time.Second:
				return response(http.StatusOK, struct{}{})
			default:
				return response(http.StatusServiceUnavailable, apiFailure{RetryMS: 10_000})
			}
		})
		service := New(Dependencies{Store: store, Network: network})
		_, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, func(p Progress) {
			if p.PollingChange != "" {
				changes = append(changes, p.PollingChange)
			}
		})
		if err != nil || !slices.Equal(changes, []PollingChange{PollRetrying, PollRecovered, PollRetrying}) {
			t.Fatal(err, time.Since(start), changes)
		}
	})
}
