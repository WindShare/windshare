package relaysetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

const maximumResponseBytes = 64 * 1024
const maximumRetry = 30 * time.Second

// codeTemporarilyUnavailable is the wire code the access service uses for a
// transient outage; it is also synthesized locally for transport failures and 5xx.
const codeTemporarilyUnavailable = "temporarily_unavailable"

type apiFailure struct {
	ErrorCode string `json:"error"`
	RetryMS   int64  `json:"retry_after_ms"`
}

// Error returns a user-facing sentence without an operation prefix: callers
// (the wind CLI) already label the failure with the operation, and the other
// setup errors carry no prefix. Unavailability is described in words; any other
// code is kept verbatim so the relay's own reason stays visible.
func (failure *apiFailure) Error() string {
	if failure.ErrorCode == codeTemporarilyUnavailable {
		return "relay is unreachable or temporarily unavailable"
	}
	return "relay reported " + failure.ErrorCode
}

func (failure *apiFailure) delay() time.Duration {
	milliseconds := min(max(failure.RetryMS, time.Second.Milliseconds()), maximumRetry.Milliseconds())
	return time.Duration(milliseconds) * time.Millisecond
}
func (failure *apiFailure) temporary() bool {
	switch failure.ErrorCode {
	case "authorization_pending", "slow_down", codeTemporarilyUnavailable:
		return true
	}
	return false
}

type discovery struct {
	Platform         string                       `json:"platform"`
	Node             relayprofile.NodeIdentity    `json:"-"`
	PublicRelay      serviceauthority.PublicRelay `json:"-"`
	ManagedTurn      bool                         `json:"managed_turn,omitempty"`
	Version          int                          `json:"version"`
	Access           string                       `json:"access"`
	RelayURL         string                       `json:"relay_url"`
	ConsoleURL       string                       `json:"console_url"`
	OfferedFrontend  string                       `json:"frontend_url"`
	AccountLoginPage string                       `json:"account_login_page"`
}

func (run *workflow) call(ctx context.Context, method, address string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return errors.New("invalid access endpoint")
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := run.dependencies.HTTP.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &apiFailure{ErrorCode: codeTemporarilyUnavailable, RetryMS: 5_000}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maximumResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &apiFailure{ErrorCode: codeTemporarilyUnavailable, RetryMS: 5_000}
	}
	if len(data) > maximumResponseBytes {
		return errors.New("access service response exceeds the size limit")
	}
	if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusCreated {
		if json.Unmarshal(data, out) != nil {
			return errors.New("invalid access service response")
		}
		return nil
	}
	failure := &apiFailure{}
	if response.StatusCode >= 500 {
		failure.ErrorCode = codeTemporarilyUnavailable
		failure.RetryMS = 5_000
	} else if json.Unmarshal(data, failure) != nil || failure.ErrorCode == "" {
		return errors.New("unsupported relay access endpoint")
	}
	switch failure.ErrorCode {
	case "access_denied":
		return ErrDenied
	case "expired_token":
		return ErrExpired
	}
	return failure
}
func (run *workflow) discover(ctx context.Context, address string) (discovery, error) {
	var result discovery
	parsed, err := url.Parse(address)
	if err != nil {
		return result, errors.New("invalid relay URL")
	}
	if parsed.Scheme == "wss" {
		parsed.Scheme = "https"
	}
	if parsed.Scheme == "ws" {
		parsed.Scheme = "http"
	}
	if relayconfig.ValidateFrontURL(parsed.String()) != nil {
		return result, errors.New("relay discovery requires an HTTP(S) base URL")
	}
	parsed.Path = "/.well-known/windshare"
	var raw json.RawMessage
	if err = run.call(ctx, http.MethodGet, parsed.String(), nil, &raw); err != nil {
		return result, err
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return result, err
	}
	if result.Version == 2 {
		// Enrollment takes its address and policy from the signed payload.
		result, err = run.discoverNative(raw)
		if err != nil {
			return result, err
		}
	} else if result.Version != 1 || (result.Access != "open" && result.Access != "restricted") {
		return result, errors.New("relay discovery returned an unsupported version or access policy")
	}
	if result.Version == 1 {
		result.Node.Platform = result.Platform
	}
	if !sameRelay(address, result.RelayURL) {
		if hint, ok := networkendpoint.WebSocketBaseHint(address); ok && sameRelay(hint.URL(), result.RelayURL) {
			return result, fmt.Errorf("this is the WebSocket endpoint. Use the advertised relay_url %q", result.RelayURL)
		}
		return result, errors.New("relay discovery returned a different relay identity")
	}
	if (result.Access == "restricted" || result.ConsoleURL != "") && !secureEndpoint(result.ConsoleURL) {
		return result, errors.New("restricted relay requires HTTPS access endpoints")
	}
	if result.ConsoleURL != "" && !secureEndpoint(parsed.Scheme+"://"+parsed.Host) {
		return result, errors.New("restricted relay discovery requires HTTPS")
	}
	if result.AccountLoginPage != "" && (result.ConsoleURL == "" || !secureEndpoint(result.AccountLoginPage)) {
		return result, errors.New("invalid service account login page")
	}
	if result.OfferedFrontend != "" && !secureEndpoint(result.OfferedFrontend) {
		result.OfferedFrontend = ""
	}
	return result, nil
}
func sameRelay(left, right string) bool {
	a, errA := v2.NormalizeRelayEndpoint(left)
	b, errB := v2.NormalizeRelayEndpoint(right)
	return errA == nil && errB == nil && a.DialURL == b.DialURL
}
func secureEndpoint(address string) bool {
	if relayconfig.ValidateFrontURL(address) != nil {
		return false
	}
	parsed, err := url.Parse(address)
	if err != nil {
		return false
	}
	return parsed.Scheme == "https" || (parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || net.ParseIP(parsed.Hostname()).IsLoopback()))
}
func endpoint(base, path string) string { return strings.TrimRight(base, "/") + "/api/" + path }
