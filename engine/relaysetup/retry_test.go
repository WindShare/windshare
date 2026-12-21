package relaysetup

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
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
		{"installation cannot retry before server hint", false, false, false, 0, nil},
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
				var changes []PollingChange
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
				_, err := service.Run(ctx, Request{URL: pending.RelayURL, Operation: AddProfile}, func(p Progress) {
					if p.PollingChange != "" {
						changes = append(changes, p.PollingChange)
					}
				})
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
				if !tc.awaitApproval && !tc.stalled {
					statusErr, ok := errors.AsType[*serverStatusError](err)
					if !ok || statusErr.status != http.StatusServiceUnavailable {
						t.Fatalf("err=%v, want HTTP 503 serverStatusError", err)
					}
					if len(changes) != 0 {
						t.Fatalf("emitted retrying feedback without scheduling a retry: %v", changes)
					}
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

func TestApprovalCapsOversizedServerBackoff(t *testing.T) {
	for _, tc := range []struct {
		name            string
		firstStatus     int
		firstResponse   apiFailure
		pendingBefore   bool
		wantClaims      []time.Duration
		wantRetryAfters []time.Duration
		wantChanges     []PollingChange
		wantClampedLog  bool
	}{
		{
			name:            "503 oversized hint retries at cap and recovers",
			firstStatus:     http.StatusServiceUnavailable,
			firstResponse:   apiFailure{RetryMS: 600_000},
			pendingBefore:   true,
			wantClaims:      []time.Duration{0, maximumApprovalRetryDelay, maximumApprovalRetryDelay + 5*time.Second},
			wantRetryAfters: []time.Duration{maximumApprovalRetryDelay, 5 * time.Second},
			wantChanges:     []PollingChange{PollRetrying, PollRecovered},
			wantClampedLog:  true,
		},
		{
			name:            "slow_down MaxInt64 retries at cap without outage notice",
			firstStatus:     http.StatusTooManyRequests,
			firstResponse:   apiFailure{ErrorCode: codeSlowDown, RetryMS: math.MaxInt64},
			wantClaims:      []time.Duration{0, maximumApprovalRetryDelay},
			wantRetryAfters: []time.Duration{maximumApprovalRetryDelay},
			wantClampedLog:  true,
		},
		{
			name:            "exact 1m slow_down is honored without clamping",
			firstStatus:     http.StatusTooManyRequests,
			firstResponse:   apiFailure{ErrorCode: codeSlowDown, RetryMS: maximumApprovalRetryDelay.Milliseconds()},
			wantClaims:      []time.Duration{0, maximumApprovalRetryDelay},
			wantRetryAfters: []time.Duration{maximumApprovalRetryDelay},
			wantClampedLog:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				store := &memoryStore{saved: pendingCredential(start)}
				pending := store.saved.onlyPairing()
				pending.phase = awaiting{Enrollment: pending.enrollment()}
				setExpiry(pending, start.Add(15*time.Minute).UnixMilli())

				var (
					logs        bytes.Buffer
					claims      []time.Duration
					retryAfters []time.Duration
					changes     []PollingChange
				)
				network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/enrollments/installed" {
						return response(http.StatusOK, struct{}{})
					}
					claims = append(claims, time.Since(start))
					switch len(claims) {
					case 1:
						return response(tc.firstStatus, tc.firstResponse)
					case 2:
						if tc.pendingBefore {
							return response(http.StatusAccepted, apiFailure{ErrorCode: codeAuthorizationPending, RetryMS: 5_000})
						}
					}
					return response(http.StatusOK, credentialResponse{ID: "credential", AccessKey: "paired"})
				})
				service := New(Dependencies{
					Store:   store,
					Network: network,
					Log:     slog.New(slog.NewJSONHandler(&logs, nil)),
				})
				result, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, func(p Progress) {
					if p.RetryAfter > 0 {
						retryAfters = append(retryAfters, p.RetryAfter)
					}
					if p.PollingChange != "" {
						changes = append(changes, p.PollingChange)
					}
				})
				if err != nil || result.CredentialID != "credential" {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				if !slices.Equal(claims, tc.wantClaims) {
					t.Fatalf("claims=%v, want %v", claims, tc.wantClaims)
				}
				if !slices.Equal(retryAfters, tc.wantRetryAfters) {
					t.Fatalf("retryAfters=%v, want %v", retryAfters, tc.wantRetryAfters)
				}
				if !slices.Equal(changes, tc.wantChanges) {
					t.Fatalf("changes=%v, want %v", changes, tc.wantChanges)
				}
				hasClampedLog := strings.Contains(logs.String(), `"relay_approval_retry_clamped"`)
				if hasClampedLog != tc.wantClampedLog {
					t.Fatalf("clamped log present=%t, want %t; logs=%s", hasClampedLog, tc.wantClampedLog, logs.String())
				}
			})
		})
	}
}

func TestInstallationProtocolResponseClearsOutageWithinWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		store := &memoryStore{saved: pendingCredential(start)}
		pending := store.saved.onlyPairing()
		var changes []PollingChange
		network := fakeNetwork(func(*http.Request) (*http.Response, error) {
			switch time.Since(start) {
			case 6 * time.Second:
				return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeSlowDown, RetryMS: 6_000})
			case 18 * time.Second:
				return response(http.StatusOK, struct{}{})
			default:
				return response(http.StatusServiceUnavailable, apiFailure{RetryMS: 6_000})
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

func TestInstallationWindowBoundsRateLimitsAndStateMismatches(t *testing.T) {
	t.Run("transient slow_down recovers within window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			store := &memoryStore{saved: pendingCredential(start)}
			pending := store.saved.onlyPairing()
			var attempts []time.Duration
			network := fakeNetwork(func(*http.Request) (*http.Response, error) {
				attempts = append(attempts, time.Since(start))
				if len(attempts) == 1 {
					return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeSlowDown, RetryMS: 10_000})
				}
				return response(http.StatusOK, struct{}{})
			})
			service := New(Dependencies{Store: store, Network: network})
			result, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
			if err != nil || result.CredentialID != "credential" || !slices.Equal(attempts, []time.Duration{0, 10 * time.Second}) {
				t.Fatalf("result=%+v err=%v attempts=%v", result, err, attempts)
			}
		})
	})

	t.Run("repeated slow_down stops within window and preserves cause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			store := &memoryStore{saved: pendingCredential(start)}
			pending := store.saved.onlyPairing()
			throttled := true
			var attempts []time.Duration
			network := fakeNetwork(func(*http.Request) (*http.Response, error) {
				attempts = append(attempts, time.Since(start))
				if throttled {
					return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeSlowDown, RetryMS: 10_000})
				}
				return response(http.StatusOK, struct{}{})
			})
			service := New(Dependencies{Store: store, Network: network})
			request := Request{URL: pending.RelayURL, Operation: AddProfile}
			_, err := service.Run(t.Context(), request, nil)
			failure, ok := errors.AsType[*apiFailure](err)
			if !ok || failure.ErrorCode != codeSlowDown || failure.status != http.StatusTooManyRequests {
				t.Fatalf("err=%v, want slow_down apiFailure", err)
			}
			if time.Since(start) != 20*time.Second || !slices.Equal(attempts, []time.Duration{0, 10 * time.Second, 20 * time.Second}) {
				t.Fatalf("elapsed=%v attempts=%v", time.Since(start), attempts)
			}
			if setupRecovery(t, err).Action != RecoveryContinue || !unchangedAfterResume(pending, store.saved.onlyPairing()) {
				t.Fatalf("lost resumable pairing: %v", err)
			}
			throttled = false
			if _, err = service.Run(t.Context(), request, nil); err != nil || store.saved.onlyPairing() != nil {
				t.Fatalf("manual resume failed: %v", err)
			}
		})
	})

	t.Run("alternating 503 and slow_down cannot extend installation window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			store := &memoryStore{saved: pendingCredential(start)}
			pending := store.saved.onlyPairing()
			var attempts []time.Duration
			var changes []PollingChange
			network := fakeNetwork(func(*http.Request) (*http.Response, error) {
				elapsed := time.Since(start)
				attempts = append(attempts, elapsed)
				if elapsed == 20*time.Second {
					return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeSlowDown, RetryMS: 7_000})
				}
				return response(http.StatusServiceUnavailable, apiFailure{RetryMS: 10_000})
			})
			service := New(Dependencies{Store: store, Network: network})
			_, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, func(p Progress) {
				if p.PollingChange != "" {
					changes = append(changes, p.PollingChange)
				}
			})
			statusErr, ok := errors.AsType[*serverStatusError](err)
			if !ok || statusErr.status != http.StatusServiceUnavailable {
				t.Fatalf("err=%v, want HTTP 503 serverStatusError", err)
			}
			if time.Since(start) != 27*time.Second || !slices.Equal(attempts, []time.Duration{0, 10 * time.Second, 20 * time.Second, 27 * time.Second}) {
				t.Fatalf("elapsed=%v attempts=%v", time.Since(start), attempts)
			}
			if !slices.Equal(changes, []PollingChange{PollRetrying, PollRecovered}) {
				t.Fatalf("changes=%v, want [retrying recovered]", changes)
			}
			if setupRecovery(t, err).Action != RecoveryContinue || !unchangedAfterResume(pending, store.saved.onlyPairing()) {
				t.Fatalf("lost resumable pairing: %v", err)
			}
		})
	})

	t.Run("authorization_pending during installation fails immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			store := &memoryStore{saved: pendingCredential(start)}
			pending := store.saved.onlyPairing()
			attempts := 0
			network := fakeNetwork(func(*http.Request) (*http.Response, error) {
				attempts++
				return response(http.StatusAccepted, apiFailure{ErrorCode: codeAuthorizationPending, RetryMS: 5_000})
			})
			service := New(Dependencies{Store: store, Network: network})
			_, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
			failure, ok := errors.AsType[*apiFailure](err)
			if !ok || failure.ErrorCode != codeAuthorizationPending || attempts != 1 || time.Since(start) != 0 {
				t.Fatalf("attempts=%d elapsed=%v err=%v", attempts, time.Since(start), err)
			}
			if setupRecovery(t, err).Action != RecoveryContinue || !unchangedAfterResume(pending, store.saved.onlyPairing()) {
				t.Fatalf("lost resumable pairing: %v", err)
			}
		})
	})

	t.Run("huge slow_down hint stops immediately without overflow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			store := &memoryStore{saved: pendingCredential(start)}
			pending := store.saved.onlyPairing()
			attempts := 0
			network := fakeNetwork(func(*http.Request) (*http.Response, error) {
				attempts++
				return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeSlowDown, RetryMS: math.MaxInt64})
			})
			service := New(Dependencies{Store: store, Network: network})
			_, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
			failure, ok := errors.AsType[*apiFailure](err)
			if !ok || failure.ErrorCode != codeSlowDown || attempts != 1 || time.Since(start) != 0 {
				t.Fatalf("attempts=%d elapsed=%v err=%v", attempts, time.Since(start), err)
			}
			if setupRecovery(t, err).Action != RecoveryContinue || !unchangedAfterResume(pending, store.saved.onlyPairing()) {
				t.Fatalf("lost resumable pairing: %v", err)
			}
		})
	})

	t.Run("stalled retry after slow_down reports timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			store := &memoryStore{saved: pendingCredential(start)}
			pending := store.saved.onlyPairing()
			attempts := 0
			network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
				attempts++
				if attempts == 1 {
					return response(http.StatusTooManyRequests, apiFailure{ErrorCode: codeSlowDown, RetryMS: 5_000})
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
			service := New(Dependencies{Store: store, Network: network})
			_, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
			if attempts != 2 || time.Since(start) != installationRecoveryWindow || ConnectionProblemOf(err) != problemTimeout {
				t.Fatalf("attempts=%d elapsed=%v problem=%q err=%v", attempts, time.Since(start), ConnectionProblemOf(err), err)
			}
			if setupRecovery(t, err).Action != RecoveryContinue || !unchangedAfterResume(pending, store.saved.onlyPairing()) {
				t.Fatalf("lost resumable pairing: %v", err)
			}
		})
	})
}

func TestPollingRecoversFromDNSNotFound(t *testing.T) {
	directErr := &net.DNSError{Err: "no such host", Name: "console.example", IsNotFound: true}
	proxyErr := &net.OpError{Op: "proxyconnect", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "proxy.example", IsNotFound: true}}
	for _, tc := range []struct {
		name        string
		err         error
		useProxy    bool
		wantProblem ConnectionProblem
	}{
		{"direct", directErr, false, problemDNS},
		{"proxy", proxyErr, true, problemProxy},
	} {
		t.Run(tc.name+"/recovers across phases", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				store := &memoryStore{saved: pendingCredential(start)}
				pending := store.saved.onlyPairing()
				pending.phase = awaiting{Enrollment: pending.enrollment()}
				claims, installs := 0, 0
				network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/enrollments/claim":
						claims++
						if claims <= 2 {
							return nil, tc.err
						}
						return response(http.StatusOK, credentialResponse{ID: "credential", AccessKey: "paired"})
					case "/api/enrollments/installed":
						installs++
						if installs <= 2 {
							return nil, tc.err
						}
						return response(http.StatusOK, struct{}{})
					default:
						t.Fatalf("unexpected request %s", req.URL)
						return nil, nil
					}
				})
				if tc.useProxy {
					network.proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.example:8080"})
				}
				service := New(Dependencies{Store: store, Network: network})
				result, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
				if err != nil || result.CredentialID != "credential" || store.saved.onlyPairing() != nil {
					t.Fatalf("result=%+v err=%v pending=%+v", result, err, store.saved.onlyPairing())
				}
				if claims != 3 || installs != 3 {
					t.Fatalf("claims=%d installs=%d, want 3 and 3", claims, installs)
				}
			})
		})

		t.Run(tc.name+"/persistent outage stops at installation window", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				store := &memoryStore{saved: pendingCredential(start)}
				pending := store.saved.onlyPairing()
				attempts := 0
				network := fakeNetwork(func(*http.Request) (*http.Response, error) {
					attempts++
					return nil, tc.err
				})
				if tc.useProxy {
					network.proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.example:8080"})
				}
				service := New(Dependencies{Store: store, Network: network})
				_, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
				if time.Since(start) != installationRecoveryWindow-defaultRetryDelay || attempts != 6 {
					t.Fatalf("elapsed=%v attempts=%d err=%v", time.Since(start), attempts, err)
				}
				if got := ConnectionProblemOf(err); got != tc.wantProblem {
					t.Fatalf("problem=%q, want %q (err=%v)", got, tc.wantProblem, err)
				}
				if setupRecovery(t, err).Action != RecoveryContinue || !unchangedAfterResume(pending, store.saved.onlyPairing()) {
					t.Fatalf("lost resumable pairing: %v", err)
				}
			})
		})
	}
}

func TestInitialSetupFailsImmediatelyOnDNSNotFound(t *testing.T) {
	dnsErr := &net.DNSError{Err: "no such host", Name: "missing.example", IsNotFound: true}
	for _, stage := range []string{"discovery", "enrollment creation"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				store := &memoryStore{saved: prior()}
				attempts := 0
				handler := fakeHTTP(func(req *http.Request) (*http.Response, error) {
					attempts++
					if stage == "enrollment creation" && req.URL.Path == "/.well-known/windshare" {
						return response(http.StatusOK, discovery{
							Version: 1, Access: "restricted",
							RelayURL: "https://relay.example", ConsoleURL: "https://missing.example",
						})
					}
					if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.GetConn != nil {
						trace.GetConn(req.Host)
					}
					return nil, dnsErr
				})
				service := New(Dependencies{Store: store, Network: Network{client: handler, public: handler}})
				_, err := service.Run(t.Context(), Request{
					URL: "https://relay.example", DeviceName: "Laptop",
					Operation: AddProfile, TrustedConsoleOrigin: "https://missing.example",
				}, nil)
				wantAttempts := 1
				if stage == "enrollment creation" {
					wantAttempts = 2
				}
				if time.Since(start) != 0 || attempts != wantAttempts || !errors.Is(err, dnsErr) || ConnectionProblemOf(err) != problemDNS {
					t.Fatalf("elapsed=%v attempts=%d problem=%q err=%v", time.Since(start), attempts, ConnectionProblemOf(err), err)
				}
				if store.saved.onlyPairing() != nil || setupRecovery(t, err).Action != RecoveryRestart {
					t.Fatalf("initial failure retained pending pairing: %+v %v", store.saved.onlyPairing(), err)
				}
			})
		})
	}
}
