// Package supershare redeems desktop entitlements independently of network admission.
package supershare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/core/urlhost"
)

type Plan string

const (
	Month              Plan = "month"
	LongTerm           Plan = "long_term"
	maxAttempts             = 2
	attemptTimeout          = 6 * time.Second
	totalTimeout            = maxAttempts * attemptTimeout
	serverRetryBackoff      = 250 * time.Millisecond
	// Matches MAX_REDEEM_BYTES in services/donations/src/supershare/redeem.ts so
	// oversized codes fail locally as ErrInvalidCode instead of HTTP 413 -> ErrUnavailable.
	maxRequestBytes  = 1024
	maxResponseBytes = 4096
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
	// A redirect can forward the bearer code and its replay key to a different service.
	return &Client{endpoint: base + "/v1/supershare/redeem", http: &http.Client{
		Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Client) Redeem(ctx context.Context, code, key string) (Plan, error) {
	if c.endpoint == "" || ctx.Err() != nil {
		return "", ErrUnavailable
	}
	body, err := json.Marshal(struct {
		Code string `json:"code"`
	}{code})
	if err != nil {
		return "", ErrUnavailable
	}
	if len(body) > maxRequestBytes {
		return "", ErrInvalidCode
	}
	ctx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()
	for attempt := range maxAttempts {
		attemptCtx, end := context.WithTimeout(ctx, attemptTimeout)
		plan, retry, err := c.attempt(attemptCtx, body, key)
		end()
		if retry == retryNone || attempt == maxAttempts-1 || ctx.Err() != nil {
			return plan, err
		}
		if retry == retryAfterBackoff && !waitBackoff(ctx, serverRetryBackoff) {
			return "", ErrUnavailable
		}
	}
	return "", ErrUnavailable
}

func (c *Client) attempt(ctx context.Context, body []byte, key string) (Plan, retryMode, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", retryNone, ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	res, err := c.http.Do(req)
	if err != nil {
		return "", timeoutRetry(ctx, err), ErrUnavailable
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode >= 500 && res.StatusCode < 600:
		return "", retryAfterBackoff, ErrUnavailable
	case res.StatusCode == http.StatusTooManyRequests:
		return "", retryNone, &RateLimited{RetryAfterSeconds: retryAfter(res.Header.Get("Retry-After"), time.Now())}
	case res.StatusCode != http.StatusOK && res.StatusCode != http.StatusBadRequest:
		return "", retryNone, ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return "", timeoutRetry(ctx, err), ErrUnavailable
	}
	var reply struct {
		Plan  Plan   `json:"plan"`
		Error string `json:"error"`
	}
	if len(raw) > maxResponseBytes || json.Unmarshal(raw, &reply) != nil {
		return "", retryNone, ErrUnavailable
	}
	if res.StatusCode == http.StatusBadRequest && reply.Error == "supershare_code_invalid" {
		return "", retryNone, ErrInvalidCode
	}
	if res.StatusCode == http.StatusOK && (reply.Plan == Month || reply.Plan == LongTerm) {
		return reply.Plan, retryNone, nil
	}
	return "", retryNone, ErrUnavailable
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
			for _, child := range joined.Unwrap() {
				if hasTimeout(child) {
					return true
				}
			}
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

func retryAfter(raw string, now time.Time) uint32 {
	if n, err := strconv.ParseUint(raw, 10, 32); err == nil {
		return uint32(n)
	}
	if date, err := http.ParseTime(raw); err == nil && date.After(now) {
		seconds := date.Unix() - now.Unix()
		return uint32(min(seconds, 1<<32-1))
	}
	return 0
}
