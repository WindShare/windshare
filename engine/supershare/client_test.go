package supershare

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	now := time.Now().UTC()
	if retryAfter(now.Add(time.Minute).Format(http.TimeFormat), now) != 60 || retryAfter("-1", now) != 0 {
		t.Fatal("invalid retry timing")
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
