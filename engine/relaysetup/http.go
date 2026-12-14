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
	// maximumAdvertisedRelayURLBytes bounds the advertised relay_url echoed in
	// discovery mismatch errors and structured logs.
	maximumAdvertisedRelayURLBytes = 512

	relayIdentityMismatchMessage = "relay discovery returned a different relay identity"
	webSocketEndpointMessage     = "this is the WebSocket endpoint"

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

var (
	errDiscoveryWhitespace = fmt.Errorf("%w: contains whitespace or invisible spacing; remove it from the address", relayconfig.ErrRelayURL)
	errDiscoveryEmptyPort  = fmt.Errorf("%w: port cannot be empty; remove the trailing \":\" or specify a port", relayconfig.ErrRelayURL)
	errDiscoveryQuery      = fmt.Errorf("%w: relay discovery does not accept query parameters; use the relay base URL", relayconfig.ErrRelayURL)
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

// relayIdentityError records a discovery relay_url that does not match the
// entered address. Only a bounded, safe, discoverable URL is retained so error
// messages and structured logs never echo oversized text or suggest an address
// that discovery itself would reject.
type relayIdentityError struct {
	advertised        string
	websocketEndpoint bool
}

func newRelayIdentityError(advertised string, websocketEndpoint bool) *relayIdentityError {
	if !validAdvertisedRelayURL(advertised) {
		advertised = ""
	}
	return &relayIdentityError{
		advertised:        advertised,
		websocketEndpoint: websocketEndpoint,
	}
}

func (failure *relayIdentityError) Error() string {
	if failure.websocketEndpoint {
		if failure.advertised == "" {
			return webSocketEndpointMessage + "; use the relay base URL instead"
		}
		return fmt.Sprintf("%s; use the advertised relay_url %q", webSocketEndpointMessage, failure.advertised)
	}
	if failure.advertised == "" {
		return relayIdentityMismatchMessage
	}
	return fmt.Sprintf("%s; the relay advertises relay_url %q", relayIdentityMismatchMessage, failure.advertised)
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
	if mismatch, ok := errors.AsType[*relayIdentityError](err); ok && mismatch.advertised != "" {
		return slog.String("advertised_relay_url", mismatch.advertised), true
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
	parsed, err := discoveryBaseURL(address)
	if err != nil {
		return result, err
	}
	// RFC 8615: WindShare discovery lives at origin root even for subpath mounts.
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
		hint, ok := networkendpoint.WebSocketBaseHint(address)
		websocketEndpoint := ok && sameRelay(hint.URL(), result.RelayURL)
		return result, newRelayIdentityError(result.RelayURL, websocketEndpoint)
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

// discoveryBaseURL validates address as a relay discovery base URL and maps
// ws(s) schemes to http(s) for /.well-known/windshare requests.
//
// It delegates base relay-address rules to relayconfig.ValidateRelayURL so
// malformed addresses report the same ErrRelayURL diagnostic and usage exit
// code as share --relay and relay enable/disable/remove/cancel. Discovery
// additionally rejects query parameters, empty trailing-colon ports, and raw
// interior whitespace or BOMs that url.URL.String() escaping would hide.
func discoveryBaseURL(address string) (*url.URL, error) {
	if err := relayconfig.ValidateRelayURL(address); err != nil {
		if isDiscoveryQueryRejection(address, err) {
			return nil, errDiscoveryQuery
		}
		return nil, err
	}
	if strings.ContainsFunc(address, isForbiddenDiscoveryRune) {
		return nil, errDiscoveryWhitespace
	}
	parsed, err := url.Parse(normalizeDiscoveryScheme(address))
	if err != nil {
		return nil, relayconfig.ErrRelayURL
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return nil, errDiscoveryEmptyPort
	}
	if parsed.RawQuery != "" {
		return nil, errDiscoveryQuery
	}
	return parsed, nil
}

// isDiscoveryQueryRejection maps query-only ValidateRelayURL failures (such as
// reserved share_id, a bare trailing "?", or invalid query bytes on an
// otherwise valid base URL) onto the discovery no-query rule so discovery never
// suggests that changing query parameters would succeed.
func isDiscoveryQueryRejection(address string, err error) bool {
	if errors.Is(err, v2.ErrRelayEndpointWhitespace) || strings.ContainsRune(address, '#') {
		return false
	}
	if errors.Is(err, relayconfig.ErrReservedRelayQuery) {
		return true
	}
	base, _, hasQuery := strings.Cut(address, "?")
	return hasQuery && relayconfig.ValidateRelayURL(base) == nil
}

func isForbiddenDiscoveryRune(value rune) bool {
	return unicode.IsSpace(value) || value == '\ufeff'
}

func normalizeDiscoveryScheme(raw string) string {
	switch {
	case len(raw) >= len("wss://") && strings.EqualFold(raw[:len("wss://")], "wss://"):
		return "https://" + raw[len("wss://"):]
	case len(raw) >= len("ws://") && strings.EqualFold(raw[:len("ws://")], "ws://"):
		return "http://" + raw[len("ws://"):]
	default:
		return raw
	}
}

// validAdvertisedRelayURL enforces the same base-URL contract as discover() in
// addition to display-character safety, so echoing a remote relay_url never
// injects free-form text or suggests an address that discovery itself rejects.
func validAdvertisedRelayURL(advertised string) bool {
	if advertised == "" || len(advertised) > maximumAdvertisedRelayURLBytes || !utf8.ValidString(advertised) {
		return false
	}
	if strings.ContainsFunc(advertised, isUnsafeAdvertisedURLRune) {
		return false
	}
	_, err := discoveryBaseURL(advertised)
	return err == nil
}

// isUnsafeControlOrFormatRune matches control, format/bidi, and Unicode
// line/paragraph separator runes that can forge terminal or UI display.
func isUnsafeControlOrFormatRune(value rune) bool {
	return unicode.IsControl(value) || unicode.Is(unicode.Cf, value) ||
		unicode.Is(unicode.Zl, value) || unicode.Is(unicode.Zp, value)
}

// isUnsafeAdvertisedURLRune additionally rejects whitespace, non-printable
// runes, and literal quotes so %q always echoes the advertised URL verbatim.
func isUnsafeAdvertisedURLRune(value rune) bool {
	return unicode.IsSpace(value) || isUnsafeControlOrFormatRune(value) || !unicode.IsPrint(value) || value == '"'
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
