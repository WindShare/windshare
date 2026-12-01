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
	"strings"
	"testing"
	"time"
)

type interruptedBody struct{}

func (interruptedBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestRetryDelayBoundsBeforeDurationConversion(t *testing.T) {
	for _, test := range []struct {
		milliseconds int64
		expected     time.Duration
	}{
		{math.MaxInt64, maximumRetry},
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
		{"unknown code", "invalid_request", "relay reported invalid_request"},
		{"empty code", "", "relay rejected the request"},
		{"control only", "\x1b\n\r\t  ", "relay rejected the request"},
		{"sanitizes controls and newlines", "bad\ncode\x1b\tvalue", "relay reported bad code value"},
		{"truncates oversized code", longCode, "relay reported " + strings.Repeat("a", maximumReportedCodeBytes) + "..."},
		{"truncates utf8 safely", longUTF8, "relay reported " + strings.Repeat("界", maximumReportedCodeBytes/3) + "..."},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := (&apiFailure{ErrorCode: test.code}).Error(); got != test.expected {
				t.Fatalf("Error() for %q = %q; expected %q", test.code, got, test.expected)
			}
		})
	}
}

func TestTransportErrorClassifiesAndUnwrapsCauses(t *testing.T) {
	refused := errors.New("dial tcp 127.0.0.1:1: connect: connection refused")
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
		{"connection refused", refused, false, "could not reach relay"},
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
		err       error
		wantOK    bool
		wantStage string
		wantDelay time.Duration
	}{
		{"transport error", &transportError{cause: errors.New("refused")}, true, codeTemporarilyUnavailable, defaultRetryDelay},
		{"server 5xx", statusErr, true, codeTemporarilyUnavailable, defaultRetryDelay},
		{"api slow_down", &apiFailure{ErrorCode: codeSlowDown, RetryMS: 7_000}, true, codeSlowDown, 7 * time.Second},
		{"api pending", &apiFailure{ErrorCode: codeAuthorizationPending, RetryMS: 3_000}, true, codeAuthorizationPending, 3 * time.Second},
		{"api unavailable", &apiFailure{ErrorCode: codeTemporarilyUnavailable, RetryMS: 2_000}, true, codeTemporarilyUnavailable, 2 * time.Second},
		{"api terminal refusal", &apiFailure{ErrorCode: "invalid_request"}, false, "", 0},
		{"api credential capacity", &apiFailure{ErrorCode: codeCredentialCapacity}, false, "", 0},
		{"plain error", errors.New("boom"), false, "", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			stage, delay, ok := transientFailure(test.err)
			if ok != test.wantOK || stage != test.wantStage || delay != test.wantDelay {
				t.Fatalf("transientFailure() = (%q, %s, %t), want (%q, %s, %t)",
					stage, delay, ok, test.wantStage, test.wantDelay, test.wantOK)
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
			HTTP: fakeHTTP(func(*http.Request) (*http.Response, error) {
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
		pending := expiredPending(time.Now().Add(time.Hour))
		store := &memoryStore{saved: Snapshot{Pending: pending}}
		service := New(Dependencies{
			Store: store,
			HTTP: fakeHTTP(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(""))}, nil
			}),
			Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		err := service.Cancel(t.Context(), pending.RelayURL)
		if err == nil || err.Error() != "relay is temporarily unavailable (HTTP 503)" {
			t.Fatalf("Cancel error = %v", err)
		}
		var record map[string]any
		if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
			t.Fatalf("log json: %v (%q)", err, logs.String())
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
			HTTP: fakeHTTP(func(*http.Request) (*http.Response, error) {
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
		if record["msg"] != "relay_setup_failed" || record["error_code"] != codeSlowDown {
			t.Fatalf("unexpected refusal log record: %v", record)
		}
	})
}
