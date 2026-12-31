package relayv2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
)

const (
	admissionHeader = "WindShare-Admission"
	ownerReserve    = "owner-reserve"
)

// WithOwnerReserve lets a sender answer a native relay's capacity hint. The
// normal upgrade carries no deployment credential, even on a reconnect.
func (options DialOptions) WithOwnerReserve(localKey string) DialOptions {
	options.ownerReserveKey = localKey
	return options
}

// WithBearer binds the credential to the configured deployment. Even a
// same-host redirect can select a different relay.
func (options DialOptions) WithBearer(token string) DialOptions {
	if token == "" {
		return options
	}
	options.ownerReserveKey = ""
	options.Header = options.Header.Clone()
	if options.Header == nil {
		options.Header = make(http.Header)
	}
	options.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{}
	if options.HTTPClient != nil {
		*client = *options.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	options.HTTPClient = client
	return options
}

func offersOwnerReserve(response *http.Response) bool {
	return response != nil && response.StatusCode == http.StatusServiceUnavailable &&
		response.Request != nil && response.Request.Response == nil &&
		response.Header.Get("Retry-After") == "" &&
		response.Header.Get(admissionHeader) == ownerReserve
}

// WebSocketRouteError identifies an observed missing route for a candidate that
// could have been copied from the full WebSocket endpoint.
type WebSocketRouteError struct {
	BaseHint networkendpoint.RelayBaseHint
	cause    error
}

func (err *WebSocketRouteError) Error() string {
	return fmt.Sprintf("WebSocket route returned HTTP 404. Check the advertised relay_url (possible base %q).", err.BaseHint.URL())
}

func (err *WebSocketRouteError) Unwrap() error { return err.cause }

// WebSocketDialError identifies a failure to establish a relay WebSocket.
// The original error remains available to diagnostics through Unwrap.
type WebSocketDialError struct {
	Cause      error
	StatusCode int
	// RetryAfter is the raw server delay. Each recovery policy bounds its own wait.
	RetryAfter time.Duration
}

func (err *WebSocketDialError) Error() string { return "WebSocket upgrade failed" }

func (err *WebSocketDialError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Cause
}

// RetryAfter returns the server's explicit delay for one endpoint's failed handshake.
func RetryAfter(failure error) time.Duration {
	if upgrade, ok := errors.AsType[*WebSocketDialError](failure); ok {
		return upgrade.RetryAfter
	}
	if rejection, ok := errors.AsType[*RelayError](failure); ok {
		return rejection.RetryAfter
	}
	return 0
}

func dialFailure(address string, response *http.Response, err error) error {
	// The HTTP client's error can include the entire handshake URL. Preserve
	// cancellation and timeout semantics without forwarding its routing query.
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	}
	failure := &WebSocketDialError{Cause: err}
	if response == nil {
		return failure
	}
	failure.StatusCode = response.StatusCode
	failure.RetryAfter = UpgradeRetryAfter(response, time.Now())
	// Only a direct 404 can diagnose the supplied address, and retiring the
	// candidate requires a plausible base hint. A 404 during an outage may recover.
	if response.StatusCode == http.StatusNotFound &&
		response.Request != nil && response.Request.Response == nil {
		if hint, ok := networkendpoint.WebSocketBaseHint(address); ok {
			return &WebSocketRouteError{BaseHint: hint, cause: failure}
		}
	}
	return failure
}

// UpgradeRetryAfter applies the same HTTP policy to registration and Origin
// probes. A capacity refusal without an explicit deadline can still offer an
// owner reserve, and protocol refusals after upgrade are share-specific.
func UpgradeRetryAfter(response *http.Response, now time.Time) time.Duration {
	if response.StatusCode != http.StatusTooManyRequests && response.StatusCode != http.StatusServiceUnavailable {
		return 0
	}
	return parseRetryAfter(response.Header.Get("Retry-After"), now)
}

func parseRetryAfter(header string, now time.Time) time.Duration {
	value := strings.TrimSpace(header)
	if value != "" && strings.Trim(value, "0123456789") == "" {
		// ParseUint saturates on range overflow. Clamp before converting seconds
		// to nanoseconds so a large valid delay cannot become an immediate retry.
		seconds, _ := strconv.ParseUint(value, 10, 64)
		return time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	return max(0, date.Sub(now))
}
