package relaysetup

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/relayconfig"
)

type interruptedBody struct{}

func (interruptedBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestRetryDelayBoundsBeforeDurationConversion(t *testing.T) {
	for _, test := range []struct {
		milliseconds int64
		expected     time.Duration
	}{
		{math.MaxInt64, time.Duration(math.MaxInt64).Truncate(time.Millisecond)},
		{math.MinInt64, time.Second},
		{5000, 5 * time.Second},
	} {
		if got := (&apiFailure{RetryMS: test.milliseconds}).delay(); got != test.expected {
			t.Fatalf("retry %d = %s; expected %s", test.milliseconds, got, test.expected)
		}
	}
}

func TestAPIFailureErrorIsPrefixFreeAndSanitized(t *testing.T) {
	longCode := strings.Repeat("a", maximumReportedCodeBytes+10)
	longUTF8 := strings.Repeat("界", 30)
	for _, test := range []struct {
		name, code, expected string
	}{
		{"temporarily unavailable", codeTemporarilyUnavailable, "relay is temporarily unavailable"},
		{"authorization pending", codeAuthorizationPending, "relay device approval is still pending"},
		{"slow down", codeSlowDown, "relay is rate-limiting setup requests; try again later"},
		{"credential capacity", codeCredentialCapacity, "relay has reached its device credential limit"},
		{"already completed", codeAlreadyCompleted, "relay enrollment was already completed"},
		{"invalid name", codeInvalidName, "relay rejected the device name"},
		{"invalid proxy source", codeInvalidProxySource, "relay could not verify client address; check its proxy source-IP header configuration"},
		{"unknown code", "invalid_request", "relay reported invalid_request"},
		{"empty code", "", "relay rejected the request"},
		{"control only", "\x1b\n\r\t  ", "relay rejected the request"},
		{"sanitizes controls and newlines", "bad\ncode\x1b\tvalue", "relay reported bad code value"},
		{"truncates oversized code", longCode, "relay reported " + strings.Repeat("a", maximumReportedCodeBytes) + "..."},
		{"truncates utf8 safely", longUTF8, "relay reported " + strings.Repeat("界", maximumReportedCodeBytes/3) + "..."},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := &apiFailure{ErrorCode: test.code}
			if got := failure.Error(); got != test.expected {
				t.Fatalf("Error() for %q = %q; expected %q", test.code, got, test.expected)
			}
			if got := errors.Is(failure, ErrInvalidProxySource); got != (test.code == codeInvalidProxySource) {
				t.Fatalf("errors.Is(%q, ErrInvalidProxySource) = %v", test.code, got)
			}
		})
	}
}

func TestTransportErrorClassifiesAndUnwrapsCauses(t *testing.T) {
	unreachable := errors.New("dial tcp 192.0.2.1:443: connect: network is unreachable")
	refused := &url.Error{Op: "Get", URL: "http://127.0.0.1:1", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}}
	winRefused := &url.Error{Op: "Get", URL: "http://127.0.0.1:1", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connectex", Err: winErrConnRefused}}}
	wantWinRefused := "could not reach relay"
	if runtime.GOOS == "windows" {
		wantWinRefused = "relay refused the connection"
	}
	dnsLookup := &url.Error{Op: "Get", URL: "https://missing.example", Err: &net.DNSError{Err: "no such host", Name: "missing.example"}}
	dnsTimeout := &url.Error{Op: "Get", URL: "https://slow.example", Err: &net.DNSError{Err: "i/o timeout", Name: "slow.example", IsTimeout: true}}
	certVerify := &url.Error{Op: "Get", URL: "https://selfsigned.example", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}
	certHost := x509.HostnameError{Host: "wrong.example"}
	certInvalid := x509.CertificateInvalidError{Reason: x509.Expired}
	certRoots := x509.SystemRootsError{Err: errors.New("missing roots")}
	tlsRecord := tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}
	tlsAlert := tls.AlertError(40)

	for _, test := range []struct {
		name        string
		cause       error
		readingBody bool
		expected    string
	}{
		{"unreachable", unreachable, false, "could not reach relay"},
		{"connection refused", refused, false, "relay refused the connection"},
		{"windows connection refused", winRefused, false, wantWinRefused},
		{"context deadline", context.DeadlineExceeded, false, "request to relay timed out"},
		{"dns timeout", dnsTimeout, false, "request to relay timed out"},
		{"dns lookup", dnsLookup, false, "could not resolve relay host"},
		{"tls verification wrapper", certVerify, false, "relay TLS certificate could not be verified"},
		{"x509 hostname", certHost, false, "relay TLS certificate could not be verified"},
		{"x509 invalid", certInvalid, false, "relay TLS certificate could not be verified"},
		{"x509 roots", certRoots, false, "relay TLS certificate could not be verified"},
		{"tls record header", tlsRecord, false, "TLS handshake with relay failed"},
		{"tls alert", tlsAlert, false, "TLS handshake with relay failed"},
		{"body interrupted", io.ErrUnexpectedEOF, true, "connection to relay was interrupted"},
		{"body timeout", context.DeadlineExceeded, true, "request to relay timed out"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := &transportError{cause: test.cause, readingBody: test.readingBody}
			if got := err.Error(); got != test.expected {
				t.Fatalf("Error() = %q; expected %q", got, test.expected)
			}
			if !errors.Is(err, test.cause) {
				t.Fatalf("Unwrap() lost underlying cause %v", test.cause)
			}
		})
	}
}

func TestServerStatusAndTransientClassification(t *testing.T) {
	statusErr := &serverStatusError{status: http.StatusBadGateway}
	if got := statusErr.Error(); got != "relay is temporarily unavailable (HTTP 502)" {
		t.Fatalf("serverStatusError.Error() = %q", got)
	}
	for _, test := range []struct {
		name      string
		phase     setupPhase
		err       error
		wantOK    bool
		wantStage string
		wantDelay time.Duration
	}{
		{"invalid console certificate", awaiting{}, &transportError{cause: x509.UnknownAuthorityError{}}, false, "", 0},
		{"tls handshake error", awaiting{}, &transportError{cause: tls.AlertError(40)}, false, "", 0},
		{"scheme mismatch", awaiting{}, &transportError{cause: http.ErrSchemeMismatch}, false, "", 0},
		{"dns not found", awaiting{}, &transportError{cause: &net.DNSError{IsNotFound: true}}, true, codeTemporarilyUnavailable, defaultRetryDelay},
		{"transport error", awaiting{}, &transportError{cause: errors.New("unreachable")}, true, codeTemporarilyUnavailable, defaultRetryDelay},
		{"server 5xx default delay", awaiting{}, statusErr, true, codeTemporarilyUnavailable, defaultRetryDelay},
		{"server 5xx honors retry_after_ms", awaiting{}, &serverStatusError{status: http.StatusServiceUnavailable, retryMS: 12_000}, true, codeTemporarilyUnavailable, 12 * time.Second},
		{"server 5xx clamps short retry_after_ms", awaiting{}, &serverStatusError{status: http.StatusServiceUnavailable, retryMS: 250}, true, codeTemporarilyUnavailable, time.Second},
		{"server 5xx clamps huge retry_after_ms", awaiting{}, &serverStatusError{status: http.StatusServiceUnavailable, retryMS: math.MaxInt64}, true, codeTemporarilyUnavailable, time.Duration(math.MaxInt64).Truncate(time.Millisecond)},
		{"server 5xx negative retry_after_ms uses default", awaiting{}, &serverStatusError{status: http.StatusServiceUnavailable, retryMS: -1_000}, true, codeTemporarilyUnavailable, defaultRetryDelay},
		{"api slow_down while awaiting", awaiting{}, &apiFailure{ErrorCode: codeSlowDown, RetryMS: 7_000}, true, codeSlowDown, 7 * time.Second},
		{"api slow_down while installing", installing{}, &apiFailure{ErrorCode: codeSlowDown, RetryMS: 7_000}, true, codeSlowDown, 7 * time.Second},
		{"api pending while awaiting", awaiting{}, &apiFailure{ErrorCode: codeAuthorizationPending, RetryMS: 3_000}, true, codeAuthorizationPending, 3 * time.Second},
		{"api pending while installing is terminal", installing{}, &apiFailure{ErrorCode: codeAuthorizationPending, RetryMS: 3_000}, false, "", 0},
		{"api unavailable", installing{}, &apiFailure{ErrorCode: codeTemporarilyUnavailable, RetryMS: 2_000}, true, codeTemporarilyUnavailable, 2 * time.Second},
		{"api terminal refusal", awaiting{}, &apiFailure{ErrorCode: "invalid_request"}, false, "", 0},
		{"api invalid proxy source", awaiting{}, &apiFailure{ErrorCode: codeInvalidProxySource}, false, "", 0},
		{"api credential capacity", awaiting{}, &apiFailure{ErrorCode: codeCredentialCapacity}, false, "", 0},
		{"plain error", awaiting{}, errors.New("boom"), false, "", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			stage, delay, ok := transientFailure(test.phase, test.err)
			if ok != test.wantOK || stage != test.wantStage || delay != test.wantDelay {
				t.Fatalf("transientFailure(%T) = (%q, %s, %t), want (%q, %s, %t)",
					test.phase, stage, delay, ok, test.wantStage, test.wantDelay, test.wantOK)
			}
		})
	}
}

func TestEnrollmentRejectedBeforeCreationClassification(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"invalid_proxy_source", &apiFailure{status: http.StatusBadRequest, ErrorCode: codeInvalidProxySource}, true},
		{"slow_down", &apiFailure{status: http.StatusTooManyRequests, ErrorCode: codeSlowDown, RetryMS: 5_000}, true},
		{"invalid_name", &apiFailure{status: http.StatusBadRequest, ErrorCode: codeInvalidName}, true},
		{"temporarily_unavailable", &apiFailure{status: http.StatusBadRequest, ErrorCode: codeTemporarilyUnavailable}, false},
		{"uncontracted 4xx code", &apiFailure{status: http.StatusBadRequest, ErrorCode: "invalid_request"}, false},
		{"credential_capacity", &apiFailure{status: http.StatusTooManyRequests, ErrorCode: codeCredentialCapacity}, false},
		{"already_completed", &apiFailure{status: http.StatusConflict, ErrorCode: codeAlreadyCompleted}, false},
		{"server 5xx", &serverStatusError{status: http.StatusServiceUnavailable}, false},
		{"transport error", &transportError{cause: errors.New("eof"), readingBody: true}, false},
		{"plain error", errors.New("boom"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := enrollmentRejectedBeforeCreation(test.err); got != test.want {
				t.Fatalf("enrollmentRejectedBeforeCreation(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}

func TestConfirmHonors5xxRetryAfterMS(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    int
		body      string
		wantDelay time.Duration
	}{
		{"json 503 with retry_after_ms", http.StatusServiceUnavailable, `{"error":"temporarily_unavailable","retry_after_ms":12000}`, 12 * time.Second},
		{"json 503 without retry_after_ms uses default", http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`, defaultRetryDelay},
		{"html 502 uses default", http.StatusBadGateway, `<html>bad gateway</html>`, defaultRetryDelay},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			store := &memoryStore{saved: pendingCredential(now)}
			attempts := 0
			var waits []time.Duration
			var retryProgress []Progress
			service := New(Dependencies{
				Store: store,
				Now:   func() time.Time { return now },
				Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/api/enrollments/installed" {
						t.Fatalf("unexpected endpoint %s", req.URL)
					}
					attempts++
					if attempts == 1 {
						return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body))}, nil
					}
					return response(http.StatusOK, map[string]bool{"ok": true})
				}),
				Wait: func(_ context.Context, delay time.Duration) error {
					waits = append(waits, delay)
					now = now.Add(delay)
					return nil
				},
			})
			result, err := service.Run(t.Context(), Request{URL: "https://private.example", Operation: AddProfile}, func(event Progress) {
				if event.Stage == codeTemporarilyUnavailable {
					retryProgress = append(retryProgress, event)
				}
			})
			if err != nil || result.CredentialID != "credential" {
				t.Fatalf("Run() = (%+v, %v)", result, err)
			}
			if !slices.Equal(waits, []time.Duration{test.wantDelay}) {
				t.Fatalf("waits = %v, want [%s]", waits, test.wantDelay)
			}
			if len(retryProgress) != 1 || retryProgress[0].RetryAfter != test.wantDelay {
				t.Fatalf("retry progress = %+v, want single RetryAfter=%s", retryProgress, test.wantDelay)
			}
		})
	}
}

func TestStructuredFailureLogsRetainUnderlyingDiagnostics(t *testing.T) {
	t.Run("setup transport failure logs cause", func(t *testing.T) {
		var logs bytes.Buffer
		store := &memoryStore{saved: prior()}
		service := New(Dependencies{
			Store: store,
			Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return nil, &net.DNSError{Err: "no such host", Name: "missing.example"}
			}),
			Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		_, err := service.Run(t.Context(), Request{URL: "https://missing.example", Operation: AddProfile}, nil)
		if err == nil || err.Error() != "could not resolve relay host" {
			t.Fatalf("Run error = %v", err)
		}
		var record map[string]any
		if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
			t.Fatalf("log json: %v (%q)", err, logs.String())
		}
		if record["msg"] != "relay_setup_failed" || record["reason"] != "could not resolve relay host" {
			t.Fatalf("unexpected log record: %v", record)
		}
		cause, _ := record["cause"].(string)
		if !strings.Contains(cause, "no such host") {
			t.Fatalf("log lost underlying DNS cause: %v", record)
		}
	})

	t.Run("cancel 5xx failure logs http_status", func(t *testing.T) {
		var logs bytes.Buffer
		store := &memoryStore{saved: pendingCredential(time.Now())}
		pending := store.saved.onlyPairing()
		service := New(Dependencies{
			Store: store,
			Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(""))}, nil
			}),
			Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		err := service.Cancel(t.Context(), pending.RelayURL)
		if !errors.Is(err, ErrRevocationPending) || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("Cancel error = %v", err)
		}
		var record map[string]any
		decoder := json.NewDecoder(&logs)
		for decoder.More() {
			if err := decoder.Decode(&record); err != nil {
				t.Fatal(err)
			}
			if record["msg"] == "relay_cancel_failed" {
				break
			}
		}
		if record["msg"] != "relay_cancel_failed" || record["http_status"] != float64(http.StatusServiceUnavailable) {
			t.Fatalf("unexpected cancel log record: %v", record)
		}
	})

	t.Run("setup coded refusal logs error_code", func(t *testing.T) {
		var logs bytes.Buffer
		store := &memoryStore{saved: prior()}
		service := New(Dependencies{
			Store: store,
			Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return response(http.StatusTooManyRequests, map[string]any{"error": codeSlowDown, "retry_after_ms": 5000})
			}),
			Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		_, err := service.Run(t.Context(), Request{URL: "https://relay.example", Operation: AddProfile}, nil)
		if err == nil || err.Error() != "relay is rate-limiting setup requests; try again later" {
			t.Fatalf("Run error = %v", err)
		}
		var record map[string]any
		if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
			t.Fatalf("log json: %v (%q)", err, logs.String())
		}
		if record["msg"] != "relay_setup_failed" || record["error_code"] != codeSlowDown || record["http_status"] != float64(http.StatusTooManyRequests) {
			t.Fatalf("unexpected refusal log record: %v", record)
		}
	})

	t.Run("setup identity mismatch logs advertised_relay_url", func(t *testing.T) {
		var logs bytes.Buffer
		store := &memoryStore{}
		service := New(Dependencies{
			Store: store,
			Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, map[string]any{"version": 1, "access": "open", "relay_url": "http://127.0.0.1:8787"})
			}),
			Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		_, err := service.Run(t.Context(), Request{URL: "http://localhost:8787", Operation: AddProfile, Anonymous: true}, nil)
		if err == nil || !strings.Contains(err.Error(), `"http://127.0.0.1:8787"`) {
			t.Fatalf("Run error = %v", err)
		}
		var record map[string]any
		if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
			t.Fatalf("log json: %v (%q)", err, logs.String())
		}
		if record["msg"] != "relay_setup_failed" || record["advertised_relay_url"] != "http://127.0.0.1:8787" {
			t.Fatalf("unexpected identity mismatch log record: %v", record)
		}
	})

	t.Run("setup identity mismatch omits unsafe advertised_relay_url from logs", func(t *testing.T) {
		var logs bytes.Buffer
		store := &memoryStore{}
		service := New(Dependencies{
			Store: store,
			Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, map[string]any{"version": 1, "access": "open", "relay_url": "https://relay.example/WARNING: run bad command"})
			}),
			Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		_, err := service.Run(t.Context(), Request{URL: "https://entered.example", Operation: AddProfile, Anonymous: true}, nil)
		if err == nil || err.Error() != relayIdentityMismatchMessage {
			t.Fatalf("Run error = %v, want %q", err, relayIdentityMismatchMessage)
		}
		var record map[string]any
		if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
			t.Fatalf("log json: %v (%q)", err, logs.String())
		}
		if _, exists := record["advertised_relay_url"]; exists {
			t.Fatalf("unsafe advertised_relay_url leaked into log record: %v", record)
		}
	})

	t.Run("setup websocket endpoint logs advertised_relay_url", func(t *testing.T) {
		var logs bytes.Buffer
		store := &memoryStore{}
		service := New(Dependencies{
			Store: store,
			Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, map[string]any{"version": 1, "access": "open", "relay_url": "https://relay.example"})
			}),
			Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		_, err := service.Run(t.Context(), Request{URL: "wss://relay.example" + networkendpoint.WebSocketPath, Operation: AddProfile, Anonymous: true}, nil)
		if err == nil || err.Error() != webSocketEndpointMessage+`; use the advertised relay_url "https://relay.example"` {
			t.Fatalf("Run error = %v", err)
		}
		var record map[string]any
		if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
			t.Fatalf("log json: %v (%q)", err, logs.String())
		}
		if record["msg"] != "relay_setup_failed" || record["advertised_relay_url"] != "https://relay.example" {
			t.Fatalf("unexpected websocket endpoint log record: %v", record)
		}
	})
}

func sizedRelayURL(size int) string {
	const prefix = "https://relay.example/"
	return prefix + strings.Repeat("a", size-len(prefix))
}

func TestRelayIdentityMismatchNamesAdvertisedRelayURL(t *testing.T) {
	t.Parallel()
	atLimit := sizedRelayURL(maximumAdvertisedRelayURLBytes)
	overLimit := sizedRelayURL(maximumAdvertisedRelayURLBytes + 1)
	for _, test := range []struct {
		name       string
		entered    string
		advertised string
		want       string
	}{
		{
			name:       "host alias",
			entered:    "http://localhost:8787",
			advertised: "http://127.0.0.1:8787",
			want:       `relay discovery returned a different relay identity; the relay advertises relay_url "http://127.0.0.1:8787"`,
		},
		{
			name:       "different mount",
			entered:    "https://relay.example/team",
			advertised: "https://relay.example",
			want:       `relay discovery returned a different relay identity; the relay advertises relay_url "https://relay.example"`,
		},
		{
			name:       "scheme mismatch",
			entered:    "http://relay.example",
			advertised: "https://relay.example",
			want:       `relay discovery returned a different relay identity; the relay advertises relay_url "https://relay.example"`,
		},
		{
			name:       "advertised at echo length limit",
			entered:    "https://relay.example",
			advertised: atLimit,
			want:       relayIdentityMismatchMessage + `; the relay advertises relay_url "` + atLimit + `"`,
		},
		{
			name:       "websocket endpoint takes precedence",
			entered:    "wss://relay.example" + networkendpoint.WebSocketPath,
			advertised: "https://relay.example",
			want:       `this is the WebSocket endpoint; use the advertised relay_url "https://relay.example"`,
		},
		{
			name:       "websocket endpoint at echo length limit",
			entered:    atLimit + networkendpoint.WebSocketPath,
			advertised: atLimit,
			want:       webSocketEndpointMessage + `; use the advertised relay_url "` + atLimit + `"`,
		},
		{
			name:       "websocket endpoint omits oversized advertised URL",
			entered:    overLimit + networkendpoint.WebSocketPath,
			advertised: overLimit,
			want:       webSocketEndpointMessage + "; use the relay base URL instead",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := &memoryStore{}
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, map[string]any{"version": 1, "access": "open", "relay_url": test.advertised})
			})})
			_, err := service.Run(t.Context(), Request{URL: test.entered, Operation: AddProfile, Anonymous: true}, nil)
			if err == nil || err.Error() != test.want {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if len(store.saved.Profiles) != 0 {
				t.Fatalf("mismatched relay was saved: %+v", store.saved.Profiles)
			}
		})
	}
}

func TestRelayIdentityMismatchOmitsUnusableAdvertisedRelayURL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		advertised string
	}{
		{name: "missing", advertised: ""},
		{name: "not a URL", advertised: "not a url"},
		{name: "unsupported scheme", advertised: "ftp://relay.example"},
		{name: "query parameter", advertised: "https://relay.example/?token=1"},
		{name: "trailing colon", advertised: "https://relay.example:"},
		{name: "embedded space", advertised: "https://relay.example/WARNING: run bad command"},
		{name: "non-ASCII whitespace", advertised: "https://relay.example/a\u00a0b"},
		{name: "control byte", advertised: "https://relay.example/\nforged"},
		{name: "C1 control", advertised: "https://relay.example/\u009bforged"},
		{name: "bidi override", advertised: "https://relay.example/\u202eforged"},
		{name: "literal double quote", advertised: `https://relay.example/a"b`},
		{name: "backslash", advertised: `https://relay.example/a\b`},
		{name: "private-use non-printable", advertised: "https://relay.example/\ue000"},
		{name: "dot segment", advertised: "https://relay.example/.."},
		{name: "oversized", advertised: sizedRelayURL(maximumAdvertisedRelayURLBytes + 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := &memoryStore{}
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK, map[string]any{"version": 1, "access": "open", "relay_url": test.advertised})
			})})
			_, err := service.Run(t.Context(), Request{URL: "https://entered.example", Operation: AddProfile, Anonymous: true}, nil)
			if err == nil || err.Error() != relayIdentityMismatchMessage {
				t.Fatalf("error = %v, want %q", err, relayIdentityMismatchMessage)
			}
			if len(store.saved.Profiles) != 0 {
				t.Fatalf("mismatched relay was saved: %+v", store.saved.Profiles)
			}
		})
	}
}

func TestDiscoveryRejectsRawWhitespaceAndBackslashBeforeNetwork(t *testing.T) {
	t.Parallel()
	const (
		wantWhitespace = "invalid relay URL: contains whitespace or invisible spacing; remove it from the address"
		wantFormat     = "invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"
	)
	for _, test := range []struct {
		name           string
		entered        string
		want           string
		wantWhitespace bool
	}{
		{name: "embedded space", entered: "https://relay.example/my team", want: wantWhitespace, wantWhitespace: true},
		{name: "trailing space in path", entered: "ws://relay.example/team ", want: wantWhitespace, wantWhitespace: true},
		{name: "space in host", entered: "https://my relay.example", want: wantWhitespace, wantWhitespace: true},
		{name: "non-ASCII whitespace", entered: "https://relay.example/a\u00a0b", want: wantWhitespace, wantWhitespace: true},
		{name: "BOM in host", entered: "https://\ufeffrelay.example", want: wantWhitespace, wantWhitespace: true},
		{name: "BOM at end of path", entered: "wss://relay.example/\ufeff", want: wantWhitespace, wantWhitespace: true},
		{name: "BOM inside path", entered: "wss://relay.example/\ufeff/team", want: wantWhitespace, wantWhitespace: true},
		{name: "backslash in path", entered: `https://relay.example/a\b`, want: wantFormat},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			service := New(Dependencies{
				Store: &memoryStore{},
				Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					t.Fatalf("unexpected network discovery request for %q: %s", test.entered, req.URL)
					return nil, nil
				}),
			})
			_, err := service.Run(t.Context(), Request{URL: test.entered, Operation: AddProfile, Anonymous: true}, nil)
			if err == nil || err.Error() != test.want {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if !errors.Is(err, relayconfig.ErrRelayURL) || !relayconfig.IsUsageError(err) {
				t.Fatalf("error %v is not classified as an invalid relay URL usage error", err)
			}
			if errors.Is(err, networkendpoint.ErrWhitespace) != test.wantWhitespace {
				t.Fatalf("whitespace sentinel = %v, want %v for %v", errors.Is(err, networkendpoint.ErrWhitespace), test.wantWhitespace, err)
			}
		})
	}
}
