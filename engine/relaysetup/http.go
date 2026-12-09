package relaysetup

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

const (
	maximumResponseBytes     = 64 * 1024
	maximumRetry             = 30 * time.Second
	defaultRetryDelay        = 5 * time.Second
	maximumReportedCodeBytes = 64
	// maximumAdvertisedRelayURLBytes bounds the advertised relay_url echoed by the identity-mismatch message.
	maximumAdvertisedRelayURLBytes = 512

	relayIdentityMismatchMessage = "relay discovery returned a different relay identity"

	codeAccessDenied           = "access_denied"
	codeExpiredToken           = "expired_token"
	codeTemporarilyUnavailable = "temporarily_unavailable"
	codeAuthorizationPending   = "authorization_pending"
	codeSlowDown               = "slow_down"
	codeCredentialCapacity     = "credential_capacity"
	codeAlreadyCompleted       = "already_completed"
	codeInvalidName            = "invalid_name"

	// WSAECONNREFUSED from Winsock; stdlib syscall.ECONNREFUSED on Windows is a
	// synthetic placeholder that does not match real connectex errors.
	winErrConnRefused syscall.Errno = 10061
)

// transportError preserves local network/TLS/body I/O causes for logs and
// callers while presenting a concise, prefix-free message.
type transportError struct {
	cause       error
	readingBody bool
}

func (failure *transportError) Error() string {
	switch {
	case isTimeoutError(failure.cause):
		return "request to relay timed out"
	case isTLSCertificateError(failure.cause):
		return "relay TLS certificate could not be verified"
	case isTLSHandshakeError(failure.cause):
		return "TLS handshake with relay failed"
	case isDNSLookupError(failure.cause):
		return "could not resolve relay host"
	case isConnectionRefusedError(failure.cause):
		return "relay refused the connection"
	case failure.readingBody:
		return "connection to relay was interrupted"
	default:
		return "could not reach relay"
	}
}

func (failure *transportError) Unwrap() error { return failure.cause }

// serverStatusError records an HTTP 5xx failure without overloading the remote
// JSON refusal type, keeping the status code visible to users and logs while
// honoring any server-supplied JSON retry hint.
type serverStatusError struct {
	status  int
	retryMS int64
}

func (failure *serverStatusError) Error() string {
	return fmt.Sprintf("relay is temporarily unavailable (HTTP %d)", failure.status)
}

func (failure *serverStatusError) delay() time.Duration {
	if failure.retryMS <= 0 {
		return defaultRetryDelay
	}
	return boundedRetryDelay(failure.retryMS)
}

type apiFailure struct {
	ErrorCode string `json:"error"`
	RetryMS   int64  `json:"retry_after_ms"`
}

// Error returns a user-facing message without an operation prefix: callers own
// operation labels (such as CLI command prefixes or desktop UI framing), matching
// every other error in this package. Known protocol codes are described in plain
// words; unknown codes are sanitized and kept visible so relay-specific reasons
// remain diagnosable.
func (failure *apiFailure) Error() string {
	switch failure.ErrorCode {
	case codeTemporarilyUnavailable:
		return "relay is temporarily unavailable"
	case codeAuthorizationPending:
		return "relay device approval is still pending"
	case codeSlowDown:
		return "relay is rate-limiting setup requests; try again later"
	case codeCredentialCapacity:
		return "relay has reached its device credential limit"
	case codeAlreadyCompleted:
		return "relay enrollment was already completed"
	case codeInvalidName:
		return "relay rejected the device name"
	}
	code := sanitizeRemoteCode(failure.ErrorCode)
	if code == "" {
		return "relay rejected the request"
	}
	return "relay reported " + code
}

func boundedRetryDelay(retryMS int64) time.Duration {
	milliseconds := min(max(retryMS, time.Second.Milliseconds()), maximumRetry.Milliseconds())
	return time.Duration(milliseconds) * time.Millisecond
}

func (failure *apiFailure) delay() time.Duration {
	return boundedRetryDelay(failure.RetryMS)
}

func (failure *apiFailure) temporary() bool {
	switch failure.ErrorCode {
	case codeAuthorizationPending, codeSlowDown, codeTemporarilyUnavailable:
		return true
	}
	return false
}

// transientFailure classifies failures that polling loops should back off and
// retry, mapping transport outages and 5xx responses onto the same progress
// stage while preserving distinct error types for callers and logs.
func transientFailure(err error) (stage string, delay time.Duration, ok bool) {
	if _, ok := errors.AsType[*transportError](err); ok {
		return codeTemporarilyUnavailable, defaultRetryDelay, true
	}
	if statusErr, ok := errors.AsType[*serverStatusError](err); ok {
		return codeTemporarilyUnavailable, statusErr.delay(), true
	}
	if failure, ok := errors.AsType[*apiFailure](err); ok && failure.temporary() {
		return failure.ErrorCode, failure.delay(), true
	}
	return "", 0, false
}

func logFailure(logger *slog.Logger, message string, err error, attrs ...any) {
	if detail, ok := failureDiagnosticAttr(err); ok {
		attrs = append(attrs, detail)
	}
	logger.Info(message, attrs...)
}

func failureDiagnosticAttr(err error) (slog.Attr, bool) {
	if transport, ok := errors.AsType[*transportError](err); ok && transport.cause != nil {
		return slog.Any("cause", transport.cause), true
	}
	if statusErr, ok := errors.AsType[*serverStatusError](err); ok {
		return slog.Int("http_status", statusErr.status), true
	}
	if apiErr, ok := errors.AsType[*apiFailure](err); ok {
		if code := sanitizeRemoteCode(apiErr.ErrorCode); code != "" {
			return slog.String("error_code", code), true
		}
	}
	return slog.Attr{}, false
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

func isTLSCertificateError(err error) bool {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	_, ok := errors.AsType[x509.SystemRootsError](err)
	return ok
}

func isTLSHandshakeError(err error) bool {
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	_, ok := errors.AsType[tls.AlertError](err)
	return ok
}

func isDNSLookupError(err error) bool {
	_, ok := errors.AsType[*net.DNSError](err)
	return ok
}

func isConnectionRefusedError(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	return runtime.GOOS == "windows" && errors.Is(err, winErrConnRefused)
}

func parseRetryAfterMS(data []byte) int64 {
	var hint struct {
		RetryMS int64 `json:"retry_after_ms"`
	}
	if json.Unmarshal(data, &hint) != nil || hint.RetryMS <= 0 {
		return 0
	}
	return hint.RetryMS
}

// sanitizeRemoteCode strips control characters and bounds untrusted relay error
// tokens so a remote response cannot inject terminal escapes or oversized text.
func sanitizeRemoteCode(raw string) string {
	cleaned := strings.Map(func(value rune) rune {
		switch {
		case value == '\n' || value == '\r' || value == '\t':
			return ' '
		case unicode.IsControl(value) || unicode.Is(unicode.Cf, value):
			return -1
		default:
			return value
		}
	}, strings.ToValidUTF8(raw, ""))
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if len(cleaned) <= maximumReportedCodeBytes {
		return cleaned
	}
	end := maximumReportedCodeBytes
	for end > 0 && !utf8.RuneStart(cleaned[end]) {
		end--
	}
	return strings.TrimRight(cleaned[:end], " ") + "..."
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
		return &transportError{cause: err}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maximumResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &transportError{cause: err, readingBody: true}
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
	if response.StatusCode >= 500 {
		return &serverStatusError{
			status:  response.StatusCode,
			retryMS: parseRetryAfterMS(data),
		}
	}
	failure := &apiFailure{}
	if json.Unmarshal(data, failure) != nil || failure.ErrorCode == "" {
		return errors.New("unsupported relay access endpoint")
	}
	switch failure.ErrorCode {
	case codeAccessDenied:
		return ErrDenied
	case codeExpiredToken:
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
		return result, relayIdentityMismatch(result.RelayURL)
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

// relayIdentityMismatch names the relay_url the contacted relay advertises, so
// the user can rerun setup with that address (for example when the entered URL
// is a host alias such as localhost for a relay that advertises 127.0.0.1).
// An advertised value that is not itself a valid relay address, or that is
// longer than maximumAdvertisedRelayURLBytes, is not echoed.
func relayIdentityMismatch(advertised string) error {
	if len(advertised) > maximumAdvertisedRelayURLBytes {
		return errors.New(relayIdentityMismatchMessage)
	}
	if _, err := v2.NormalizeRelayEndpoint(advertised); err != nil {
		return errors.New(relayIdentityMismatchMessage)
	}
	return fmt.Errorf("%s; the relay advertises relay_url %q", relayIdentityMismatchMessage, advertised)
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
