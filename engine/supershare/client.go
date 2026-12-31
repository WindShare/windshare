// Package supershare redeems desktop entitlements independently of network admission.
package supershare

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/urlhost"
)

type Plan string

type UnavailableReason string

const (
	Month              Plan = "month"
	LongTerm           Plan = "long_term"
	maxAttempts             = 2
	attemptTimeout          = 6 * time.Second
	totalTimeout            = maxAttempts * attemptTimeout
	serverRetryBackoff      = 250 * time.Millisecond
	// Matches MAX_REDEEM_BYTES in services/donations/src/supershare/redeem.ts so
	// oversized codes fail locally as ErrInvalidCode instead of HTTP 413 -> ErrUnavailable.
	maxRequestBytes     = 1024
	maxResponseBytes    = 4096
	maxServerErrorBytes = 64

	ReasonDisabled     UnavailableReason = "disabled"
	ReasonCanceled     UnavailableReason = "canceled"
	ReasonRequestBuild UnavailableReason = "request_build"
	ReasonTimeout      UnavailableReason = "timeout"
	ReasonDNS          UnavailableReason = "dns"
	ReasonTLS          UnavailableReason = "tls"
	ReasonNetwork      UnavailableReason = "network"
	ReasonRedirect     UnavailableReason = "redirect"
	ReasonHTTPStatus   UnavailableReason = "http_status"
	ReasonBadResponse  UnavailableReason = "bad_response"
	ReasonInvalidPlan  UnavailableReason = "invalid_plan"
)

type retryMode uint8

const (
	retryNone retryMode = iota
	retryImmediate
	retryAfterBackoff
)

var (
	ErrInvalidCode = errors.New("invalid SuperShare code")
	ErrUnavailable = errors.New("SuperShare redemption unavailable")
)

type RateLimited struct{ RetryAfterSeconds uint32 }

func (*RateLimited) Error() string { return "SuperShare redemption rate limited" }

// UnavailableError attaches sanitized operational diagnostics to ErrUnavailable
// without changing callers' errors.Is(err, ErrUnavailable) domain handling.
type UnavailableError struct {
	Reason      UnavailableReason
	HTTPStatus  int
	ServerError string
	Attempts    int
}

func (e *UnavailableError) Error() string {
	if e == nil || e.Reason == "" {
		return ErrUnavailable.Error()
	}
	return ErrUnavailable.Error() + ": " + string(e.Reason)
}

func (*UnavailableError) Unwrap() error { return ErrUnavailable }

type Client struct {
	endpoint string
	http     *http.Client
}

// ParseOrigin validates a SuperShare service origin and returns its canonical
// ASCII HTTPS origin, or an empty string when redemption is disabled.
func ParseOrigin(origin string) (string, error) {
	if origin == "" {
		return "", nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.EscapedPath() != "" && u.EscapedPath() != "/") || strings.ContainsAny(origin, "?#") {
		return "", errors.New("SuperShare service must be an HTTPS origin")
	}
	base, err := urlhost.Origin(u)
	if err != nil {
		return "", errors.New("invalid SuperShare service origin")
	}
	return base, nil
}

// Empty release configuration disables redemption without affecting other desktop operations.
func NewClient(origin string, transport http.RoundTripper) (*Client, error) {
	base, err := ParseOrigin(origin)
	if err != nil {
		return nil, err
	}
	if base == "" {
		return &Client{}, nil
	}
	if transport == nil {
		transport = proxyroute.DefaultTransport()
	}
	// A redirect can forward the bearer code and its replay key to a different service.
	return &Client{endpoint: base + "/v1/supershare/redeem", http: &http.Client{
		Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Client) Redeem(ctx context.Context, code, key string) (Plan, error) {
	if c.endpoint == "" {
		return "", &UnavailableError{Reason: ReasonDisabled}
	}
	if ctx.Err() != nil {
		return "", &UnavailableError{Reason: contextReason(ctx.Err())}
	}
	body, err := json.Marshal(struct {
		Code string `json:"code"`
	}{code})
	if err != nil {
		return "", &UnavailableError{Reason: ReasonRequestBuild}
	}
	if len(body) > maxRequestBytes {
		return "", ErrInvalidCode
	}
	// Automatic retries are only safe when an idempotency key prevents double
	// consumption or exhausting a single-use code after an ambiguous failure.
	limit, budget := maxAttempts, totalTimeout
	if key == "" {
		limit, budget = 1, attemptTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for attempt := range limit {
		attemptCtx, end := context.WithTimeout(ctx, attemptTimeout)
		plan, retry, err := c.attempt(attemptCtx, body, key)
		end()
		attempts := attempt + 1
		if retry == retryNone || attempt == limit-1 || ctx.Err() != nil {
			return plan, withAttempts(err, attempts)
		}
		if retry == retryAfterBackoff && !waitBackoff(ctx, serverRetryBackoff) {
			status := 0
			if unavailable, ok := errors.AsType[*UnavailableError](err); ok {
				status = unavailable.HTTPStatus
			}
			return "", &UnavailableError{
				Reason:     contextReason(ctx.Err()),
				HTTPStatus: status,
				Attempts:   attempts,
			}
		}
	}
	return "", &UnavailableError{Reason: ReasonNetwork, Attempts: limit}
}

func (c *Client) attempt(ctx context.Context, body []byte, key string) (Plan, retryMode, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", retryNone, &UnavailableError{Reason: ReasonRequestBuild}
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return "", timeoutRetry(ctx, err), &UnavailableError{Reason: classifyTransportError(ctx, err)}
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode >= 300 && res.StatusCode < 400:
		return "", retryNone, &UnavailableError{Reason: ReasonRedirect, HTTPStatus: res.StatusCode}
	case res.StatusCode >= 500 && res.StatusCode < 600:
		// Skip draining unknown 5xx bodies so a stalled proxy cannot block the 250ms retry backoff.
		return "", retryAfterBackoff, &UnavailableError{Reason: ReasonHTTPStatus, HTTPStatus: res.StatusCode}
	case res.StatusCode == http.StatusTooManyRequests:
		return "", retryNone, &RateLimited{RetryAfterSeconds: retryAfter(res.Header.Get("Retry-After"), time.Now())}
	case res.StatusCode != http.StatusOK && res.StatusCode != http.StatusBadRequest:
		return "", retryNone, &UnavailableError{Reason: ReasonHTTPStatus, HTTPStatus: res.StatusCode}
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return "", timeoutRetry(ctx, err), &UnavailableError{
			Reason:     classifyTransportError(ctx, err),
			HTTPStatus: res.StatusCode,
		}
	}
	var reply struct {
		Plan  Plan   `json:"plan"`
		Error string `json:"error"`
	}
	if len(raw) > maxResponseBytes || json.Unmarshal(raw, &reply) != nil {
		return "", retryNone, &UnavailableError{Reason: ReasonBadResponse, HTTPStatus: res.StatusCode}
	}
	if res.StatusCode == http.StatusBadRequest && reply.Error == "supershare_code_invalid" {
		return "", retryNone, ErrInvalidCode
	}
	if res.StatusCode == http.StatusOK && (reply.Plan == Month || reply.Plan == LongTerm) {
		return reply.Plan, retryNone, nil
	}
	if res.StatusCode == http.StatusOK {
		return "", retryNone, &UnavailableError{Reason: ReasonInvalidPlan, HTTPStatus: res.StatusCode}
	}
	return "", retryNone, &UnavailableError{
		Reason:      ReasonHTTPStatus,
		HTTPStatus:  res.StatusCode,
		ServerError: sanitizeServerError(reply.Error),
	}
}

func withAttempts(err error, attempts int) error {
	if unavailable, ok := errors.AsType[*UnavailableError](err); ok {
		unavailable.Attempts = attempts
	}
	return err
}

func contextReason(err error) UnavailableReason {
	if errors.Is(err, context.DeadlineExceeded) {
		return ReasonTimeout
	}
	return ReasonCanceled
}

func classifyTransportError(ctx context.Context, err error) UnavailableReason {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return ReasonCanceled
	}
	if timeout(err) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ReasonTimeout
	}
	if isTLSError(err) {
		return ReasonTLS
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return ReasonDNS
	}
	return ReasonNetwork
}

func isTLSError(err error) bool {
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.SystemRootsError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	_, ok := errors.AsType[tls.AlertError](err)
	return ok
}

// Keep only short machine-readable error tokens from JSON error replies so
// unexpected proxy or upstream prose cannot leak into local support logs.
func sanitizeServerError(raw string) string {
	if raw == "" || len(raw) > maxServerErrorBytes {
		return ""
	}
	for i := range len(raw) {
		ch := raw[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '_' && ch != '-' && ch != '.' {
			return ""
		}
	}
	return raw
}

func timeoutRetry(ctx context.Context, err error) retryMode {
	if timeout(err) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return retryImmediate
	}
	return retryNone
}

// (*url.Error).Timeout only checks its direct inner error, so errors.AsType[net.Error]
// stops at *url.Error and misses timeouts wrapped inside transport or fmt.Errorf layers.
func timeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrDeadlineExceeded) ||
		hasTimeout(err)
}

func hasTimeout(err error) bool {
	for err != nil {
		if t, ok := err.(interface{ Timeout() bool }); ok && t.Timeout() {
			return true
		}
		if next := errors.Unwrap(err); next != nil {
			err = next
			continue
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			return slices.ContainsFunc(joined.Unwrap(), hasTimeout)
		}
		return false
	}
	return false
}

func waitBackoff(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// Unparseable, past, or out-of-range Retry-After values return 0 so callers
// fall back to generic rate-limit guidance instead of an unreasonable countdown.
func retryAfter(raw string, now time.Time) uint32 {
	raw = strings.TrimSpace(raw)
	if n, err := strconv.ParseUint(raw, 10, 32); err == nil {
		return uint32(n)
	}
	if date, err := http.ParseTime(raw); err == nil && date.After(now) {
		if seconds := date.Unix() - now.Unix(); seconds <= math.MaxUint32 {
			return uint32(seconds)
		}
	}
	return 0
}
