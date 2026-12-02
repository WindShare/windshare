package supershare

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func TestServiceOrigin(t *testing.T) {
	for _, raw := range []string{
		"http://example.com",
		"http://127.0.0.1:8787",
		"donate.ourworld.top",
		"https://donate.ourworld.top/v1/supershare/redeem",
		"https:///bad",
		"https://example.com/sub",
		"https://a:b@example.com",
		"https://example.com?",
		"https://example.com#",
		"https:opaque",
		"https://example.com:99999",
		"https://example.com:0",
		"https://example.com:",
		"https://example.com\n",
		"https://example.com\x07",
		" ",
		"-h",
	} {
		if _, err := ParseOrigin(raw); err == nil {
			t.Errorf("ParseOrigin accepted %q", raw)
		}
		if _, err := NewClient(raw, nil); err == nil {
			t.Errorf("NewClient accepted %q", raw)
		}
	}
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"https://donate.ourworld.top", "https://donate.ourworld.top"},
		{"HTTPS://DONATE.ourworld.top:443/", "https://donate.ourworld.top"},
		{"https://[::1]:8443/", "https://[::1]:8443"},
		{"https://例子.测试/", "https://xn--fsqu00a.xn--0zwm56d"},
	} {
		got, err := ParseOrigin(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseOrigin(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}
	disabled, err := NewClient("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = disabled.Redeem(t.Context(), "code", "key"); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestRedemptionNeverFollowsRedirects(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Redeem(t.Context(), "code", "key"); !errors.Is(err, ErrUnavailable) || hits.Load() != 1 {
		t.Fatalf("hits=%d err=%v", hits.Load(), err)
	}
}

func TestRetryUsesSameRequestAndIsBounded(t *testing.T) {
	for _, kind := range []string{"timeout", "server", "persistent", "network", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				client, err := NewClient("https://donate.example", transport(func(r *http.Request) (*http.Response, error) {
					calls++
					body, err := io.ReadAll(r.Body)
					if err != nil || string(body) != `{"code":"example"}` || r.Method != "POST" || r.URL.Path != "/v1/supershare/redeem" || r.Header.Get("Idempotency-Key") != "same" || r.Header.Get("Authorization") != "" {
						t.Fatal("unexpected request")
					}
					if _, ok := r.Context().Deadline(); !ok {
						t.Fatal("missing deadline")
					}
					if calls == 1 || kind == "persistent" {
						switch kind {
						case "timeout":
							return nil, context.DeadlineExceeded
						case "network":
							return nil, io.ErrUnexpectedEOF
						case "cancel":
							cancel()
							return nil, context.DeadlineExceeded
						default:
							return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
						}
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"plan":"month"}`))}, nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				plan, err := client.Redeem(ctx, "example", "same")
				wantCalls := 2
				if kind == "network" || kind == "cancel" {
					wantCalls = 1
				}
				if calls != wantCalls {
					t.Fatalf("calls=%d", calls)
				}
				var wantElapsed time.Duration
				if kind == "server" || kind == "persistent" {
					wantElapsed = serverRetryBackoff
				}
				if got := time.Since(start); got != wantElapsed {
					t.Fatalf("elapsed=%v want=%v", got, wantElapsed)
				}
				if kind == "server" || kind == "timeout" {
					if err != nil || plan != Month {
						t.Fatalf("plan %v err %v", plan, err)
					}
				} else if !errors.Is(err, ErrUnavailable) {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestWrappedTimeoutRetryClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		bodyRead  bool
		wantRetry bool
	}{
		{"wrapped context deadline", fmt.Errorf("transport broken: %w", context.DeadlineExceeded), false, true},
		{"wrapped os deadline", fmt.Errorf("transport broken: %w", os.ErrDeadlineExceeded), false, true},
		{"wrapped dns timeout", fmt.Errorf("lookup failed: %w", &net.DNSError{IsTimeout: true}), false, true},
		{"joined op timeout", errors.Join(errors.New("write failed"), &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}), false, true},
		{"body wrapped os deadline", fmt.Errorf("read failed: %w", os.ErrDeadlineExceeded), true, true},
		{"wrapped cancel", fmt.Errorf("transport broken: %w", context.Canceled), false, false},
		{"wrapped eof", fmt.Errorf("transport broken: %w", io.ErrUnexpectedEOF), false, false},
		{"wrapped non-timeout dns", fmt.Errorf("lookup failed: %w", &net.DNSError{IsTimeout: false}), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				client, err := NewClient("https://donate.example", transport(func(*http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						if tc.bodyRead {
							return &http.Response{
								StatusCode: http.StatusOK,
								Body:       io.NopCloser(readFunc(func([]byte) (int, error) { return 0, tc.err })),
							}, nil
						}
						return nil, tc.err
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"plan":"month"}`))}, nil
				}))
				if err != nil {
					t.Fatal(err)
				}
				plan, err := client.Redeem(t.Context(), "example", "same")
				if time.Since(start) != 0 {
					t.Fatalf("timeout classification slept %v", time.Since(start))
				}
				if tc.wantRetry {
					if calls != 2 || err != nil || plan != Month {
						t.Fatalf("calls=%d plan=%v err=%v", calls, plan, err)
					}
					return
				}
				if calls != 1 || !errors.Is(err, ErrUnavailable) {
					t.Fatalf("calls=%d plan=%v err=%v", calls, plan, err)
				}
			})
		})
	}

	t.Run("attempt deadline beats non-timeout body error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			calls := 0
			client, err := NewClient("https://donate.example", transport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(readFunc(func([]byte) (int, error) {
							<-r.Context().Done()
							return 0, io.ErrUnexpectedEOF
						})),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"plan":"long_term"}`))}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			plan, err := client.Redeem(t.Context(), "example", "same")
			if calls != 2 || err != nil || plan != LongTerm || time.Since(start) != attemptTimeout {
				t.Fatalf("calls=%d plan=%v err=%v elapsed=%v", calls, plan, err, time.Since(start))
			}
		})
	})
}

func TestServerRetryBackoffHonorsContext(t *testing.T) {
	t.Run("cancel during backoff stops retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			client, err := NewClient("https://donate.example", transport(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := client.Redeem(ctx, "example", "same")
				done <- err
			}()
			synctest.Wait()
			if calls.Load() != 1 {
				t.Fatalf("calls=%d during backoff", calls.Load())
			}
			time.Sleep(serverRetryBackoff / 2)
			cancel()
			if err := <-done; !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err=%v", err)
			}
			if calls.Load() != 1 || time.Since(start) != serverRetryBackoff/2 {
				t.Fatalf("calls=%d elapsed=%v", calls.Load(), time.Since(start))
			}
		})
	})

	t.Run("deadline during backoff stops retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), serverRetryBackoff/2)
			defer cancel()
			calls := 0
			client, err := NewClient("https://donate.example", transport(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Redeem(ctx, "example", "same"); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err=%v", err)
			}
			if calls != 1 || time.Since(start) != serverRetryBackoff/2 {
				t.Fatalf("calls=%d elapsed=%v", calls, time.Since(start))
			}
		})
	})
}

func TestResponseMapping(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		plan   Plan
		err    error
	}{
		{200, `{"plan":"long_term"}`, LongTerm, nil},
		{200, `{"plan":"unknown"}`, "", ErrUnavailable},
		{200, `{"plan":"month"}` + strings.Repeat(" ", maxResponseBytes), "", ErrUnavailable},
		{400, `{"error":"supershare_code_invalid"}`, "", ErrInvalidCode},
		{400, `{"error":"invalid_source_address"}`, "", ErrUnavailable},
		{429, "", "", &RateLimited{RetryAfterSeconds: 19}},
	} {
		client, err := NewClient("https://example.com", transport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)), Header: http.Header{"Retry-After": {"19"}}}, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		plan, err := client.Redeem(t.Context(), "code", "key")
		if tc.status == 429 {
			rate, ok := errors.AsType[*RateLimited](err)
			if !ok || rate.RetryAfterSeconds != 19 {
				t.Fatal(err)
			}
		} else if plan != tc.plan || !errors.Is(err, tc.err) {
			t.Fatalf("status=%d plan=%v err=%v", tc.status, plan, err)
		}
	}
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	maxDate := now.Add(time.Duration(math.MaxUint32) * time.Second).Format(http.TimeFormat)
	overflowDate := now.Add((time.Duration(math.MaxUint32) + 1) * time.Second).Format(http.TimeFormat)
	for _, tc := range []struct {
		raw  string
		want uint32
	}{
		{" 19 ", 19},
		{now.Add(time.Minute).Format(http.TimeFormat), 60},
		{"4294967295", math.MaxUint32},
		{"4294967296", 0},
		{maxDate, math.MaxUint32},
		{overflowDate, 0},
		{now.Add(-time.Second).Format(http.TimeFormat), 0},
		{"-1", 0},
	} {
		if got := retryAfter(tc.raw, now); got != tc.want {
			t.Fatalf("retryAfter(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestEmptyIdempotencyKeyOmitsHeaderAndSkipsRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rt         transport
		wantPlan   Plan
		wantReason UnavailableReason
		wantStatus int
	}{
		{
			name: "omits header on success",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"plan":"month"}`))}, nil
			},
			wantPlan: Month,
		},
		{
			name: "does not retry 503 without idempotency key",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			},
			wantReason: ReasonHTTPStatus,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "does not retry timeout without idempotency key",
			rt: func(*http.Request) (*http.Response, error) {
				return nil, context.DeadlineExceeded
			},
			wantReason: ReasonTimeout,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				client, err := NewClient("https://donate.example", transport(func(r *http.Request) (*http.Response, error) {
					calls++
					if _, present := r.Header["Idempotency-Key"]; present {
						t.Fatalf("unexpected Idempotency-Key header: %q", r.Header.Values("Idempotency-Key"))
					}
					return tc.rt(r)
				}))
				if err != nil {
					t.Fatal(err)
				}
				plan, err := client.Redeem(t.Context(), "example", "")
				if calls != 1 || time.Since(start) != 0 {
					t.Fatalf("calls=%d elapsed=%v, want 1 call with no backoff", calls, time.Since(start))
				}
				if tc.wantPlan != "" {
					if err != nil || plan != tc.wantPlan {
						t.Fatalf("plan=%q err=%v", plan, err)
					}
					return
				}
				got, ok := errors.AsType[*UnavailableError](err)
				want := UnavailableError{Reason: tc.wantReason, HTTPStatus: tc.wantStatus, Attempts: 1}
				if !ok || *got != want {
					t.Fatalf("err=%v want %+v", err, want)
				}
			})
		})
	}
}

func TestOversizedCodeRejectedLocally(t *testing.T) {
	const jsonOverhead = len(`{"code":""}`)
	var calls atomic.Int32
	client, err := NewClient("https://example.com", transport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"supershare_code_invalid"}`))}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	// Exact 1024-byte JSON payload is still allowed through.
	if _, err = client.Redeem(t.Context(), strings.Repeat("a", maxRequestBytes-jsonOverhead), "key"); !errors.Is(err, ErrInvalidCode) || calls.Load() != 1 {
		t.Fatalf("boundary calls=%d err=%v", calls.Load(), err)
	}
	// One byte over the limit or JSON escaping past 1024 bytes fails locally without HTTP.
	for _, code := range []string{
		strings.Repeat("a", maxRequestBytes-jsonOverhead+1),
		strings.Repeat("<", 200),
	} {
		if _, err = client.Redeem(t.Context(), code, "key"); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("len=%d err=%v", len(code), err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("oversized codes sent %d HTTP requests", calls.Load()-1)
	}
	// Disabled client and canceled context still report ErrUnavailable first.
	disabled, err := NewClient("", nil)
	if err != nil {
		t.Fatal(err)
	}
	oversized := strings.Repeat("a", maxRequestBytes)
	if _, err = disabled.Redeem(t.Context(), oversized, "key"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("disabled err=%v", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = client.Redeem(canceled, oversized, "key"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("canceled err=%v", err)
	}
}

func TestUnavailableDiagnosticsPreserveContractAndSanitizeOutput(t *testing.T) {
	const secretCode = "WS-SECRET-CODE-1234"
	const secretKey = "deadbeefdeadbeefdeadbeefdeadbeef"

	assertDiag := func(t *testing.T, err error, want UnavailableError) {
		t.Helper()
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err=%v does not unwrap ErrUnavailable", err)
		}
		got, ok := errors.AsType[*UnavailableError](err)
		if !ok {
			t.Fatalf("err=%T want *UnavailableError", err)
		}
		if *got != want {
			t.Fatalf("diag=%+v want %+v", *got, want)
		}
		text := err.Error()
		if strings.Contains(text, secretCode) || strings.Contains(text, secretKey) {
			t.Fatalf("diagnostic error leaked secret: %q", text)
		}
	}

	t.Run("disabled and pre-canceled contexts", func(t *testing.T) {
		disabled, err := NewClient("", nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = disabled.Redeem(t.Context(), secretCode, secretKey)
		assertDiag(t, err, UnavailableError{Reason: ReasonDisabled})

		client, err := NewClient("https://donate.example", transport(func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected HTTP request")
			return nil, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = client.Redeem(canceled, secretCode, secretKey)
		assertDiag(t, err, UnavailableError{Reason: ReasonCanceled})

		expired, expire := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer expire()
		_, err = client.Redeem(expired, secretCode, secretKey)
		assertDiag(t, err, UnavailableError{Reason: ReasonTimeout})
	})

	cases := []struct {
		name string
		rt   transport
		want UnavailableError
	}{
		{
			name: "redirect",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusTemporaryRedirect, Body: http.NoBody}, nil
			},
			want: UnavailableError{Reason: ReasonRedirect, HTTPStatus: http.StatusTemporaryRedirect, Attempts: 1},
		},
		{
			name: "400 proxy source error",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_source_address"}`))}, nil
			},
			want: UnavailableError{Reason: ReasonHTTPStatus, HTTPStatus: http.StatusBadRequest, ServerError: "invalid_source_address", Attempts: 1},
		},
		{
			name: "400 untrusted server error prose is dropped",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":"unexpected prose ` + secretCode + `"}`))}, nil
			},
			want: UnavailableError{Reason: ReasonHTTPStatus, HTTPStatus: http.StatusBadRequest, Attempts: 1},
		},
		{
			name: "403 forbidden",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
			},
			want: UnavailableError{Reason: ReasonHTTPStatus, HTTPStatus: http.StatusForbidden, Attempts: 1},
		},
		{
			name: "413 from proxy",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Body: http.NoBody}, nil
			},
			want: UnavailableError{Reason: ReasonHTTPStatus, HTTPStatus: http.StatusRequestEntityTooLarge, Attempts: 1},
		},
		{
			name: "503 persistent after retry",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			},
			want: UnavailableError{Reason: ReasonHTTPStatus, HTTPStatus: http.StatusServiceUnavailable, Attempts: maxAttempts},
		},
		{
			name: "200 malformed json",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<html>portal</html>"))}, nil
			},
			want: UnavailableError{Reason: ReasonBadResponse, HTTPStatus: http.StatusOK, Attempts: 1},
		},
		{
			name: "200 unknown plan",
			rt: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"plan":"enterprise"}`))}, nil
			},
			want: UnavailableError{Reason: ReasonInvalidPlan, HTTPStatus: http.StatusOK, Attempts: 1},
		},
		{
			name: "dns failure",
			rt: func(*http.Request) (*http.Response, error) {
				return nil, &net.DNSError{Err: "no such host", Name: "donate.example"}
			},
			want: UnavailableError{Reason: ReasonDNS, Attempts: 1},
		},
		{
			name: "x509 tls failure",
			rt: func(*http.Request) (*http.Response, error) {
				return nil, x509.UnknownAuthorityError{}
			},
			want: UnavailableError{Reason: ReasonTLS, Attempts: 1},
		},
		{
			name: "tls alert failure",
			rt: func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("handshake: %w", tls.AlertError(42))
			},
			want: UnavailableError{Reason: ReasonTLS, Attempts: 1},
		},
		{
			name: "network eof",
			rt: func(*http.Request) (*http.Response, error) {
				return nil, io.ErrUnexpectedEOF
			},
			want: UnavailableError{Reason: ReasonNetwork, Attempts: 1},
		},
		{
			name: "timeout retries twice",
			rt: func(*http.Request) (*http.Response, error) {
				return nil, context.DeadlineExceeded
			},
			want: UnavailableError{Reason: ReasonTimeout, Attempts: maxAttempts},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, err := NewClient("https://donate.example", tc.rt)
				if err != nil {
					t.Fatal(err)
				}
				_, err = client.Redeem(t.Context(), secretCode, secretKey)
				assertDiag(t, err, tc.want)
			})
		})
	}
}
