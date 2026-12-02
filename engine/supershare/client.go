// Package supershare redeems desktop entitlements independently of network admission.
package supershare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/core/urlhost"
)

type Plan string

const (
	Month          Plan = "month"
	LongTerm       Plan = "long_term"
	attemptTimeout      = 6 * time.Second
	totalTimeout        = 2 * attemptTimeout
	// Matches MAX_REDEEM_BYTES in services/donations/src/supershare/redeem.ts so
	// oversized codes fail locally as ErrInvalidCode instead of HTTP 413 -> ErrUnavailable.
	maxRequestBytes  = 1024
	maxResponseBytes = 4096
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
	for attempt := 0; attempt < 2; attempt++ {
		attemptCtx, end := context.WithTimeout(ctx, attemptTimeout)
		plan, retry, err := c.attempt(attemptCtx, body, key)
		end()
		if !retry || ctx.Err() != nil {
			return plan, err
		}
	}
	return "", ErrUnavailable
}

func (c *Client) attempt(ctx context.Context, body []byte, key string) (Plan, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", false, ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	res, err := c.http.Do(req)
	if err != nil {
		return "", timeout(err), ErrUnavailable
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode >= 500 && res.StatusCode < 600:
		return "", true, ErrUnavailable
	case res.StatusCode == http.StatusTooManyRequests:
		return "", false, &RateLimited{RetryAfterSeconds: retryAfter(res.Header.Get("Retry-After"), time.Now())}
	case res.StatusCode != http.StatusOK && res.StatusCode != http.StatusBadRequest:
		return "", false, ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return "", timeout(err), ErrUnavailable
	}
	var reply struct {
		Plan  Plan   `json:"plan"`
		Error string `json:"error"`
	}
	if len(raw) > maxResponseBytes || json.Unmarshal(raw, &reply) != nil {
		return "", false, ErrUnavailable
	}
	if res.StatusCode == http.StatusBadRequest && reply.Error == "supershare_code_invalid" {
		return "", false, ErrInvalidCode
	}
	if res.StatusCode == http.StatusOK && (reply.Plan == Month || reply.Plan == LongTerm) {
		return reply.Plan, false, nil
	}
	return "", false, ErrUnavailable
}

func timeout(err error) bool {
	e, ok := errors.AsType[net.Error](err)
	return ok && e.Timeout()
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
