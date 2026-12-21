package relaysetup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

const (
	maximumResponseBytes     = 64 * 1024
	defaultRetryDelay        = 5 * time.Second
	maximumReportedCodeBytes = 64
	// maximumAdvertisedRelayURLBytes bounds the advertised relay_url echoed in
	// discovery mismatch errors and structured logs.
	maximumAdvertisedRelayURLBytes = 512

	relayIdentityMismatchMessage = "relay discovery returned a different relay identity"
	webSocketEndpointMessage     = "this is the WebSocket endpoint"

	codeAccessDenied              = "access_denied"
	codeExpiredToken              = "expired_token"
	codeTemporarilyUnavailable    = "temporarily_unavailable"
	codeAuthorizationPending      = "authorization_pending"
	codeSlowDown                  = "slow_down"
	codeCredentialCapacity        = "credential_capacity"
	codeAccountCredentialCapacity = "account_credential_capacity"
	codeAlreadyCompleted          = "already_completed"
	codeInvalidName               = "invalid_name"
	codeInvalidProxySource        = "invalid_proxy_source"

	// WSAECONNREFUSED from Winsock; stdlib syscall.ECONNREFUSED on Windows is a
	// synthetic placeholder that does not match real connectex errors.
	winErrConnRefused syscall.Errno = 10061
)

// ErrDiscoveryQuery identifies a discovery address carrying query parameters.
// Saved relay profiles allow routing queries (except reserved share_id), so
// rejecting queries during discovery belongs to relaysetup rather than
// relayconfig's saved-configuration ErrRelayURL diagnostic contract.
var ErrDiscoveryQuery = errors.New("relay discovery does not accept query parameters; use the relay base URL")

// ErrInvalidProxySource reports that the relay rejected a source-limited request
// because its trusted proxy did not forward one valid client IP header.
var ErrInvalidProxySource = errors.New("relay could not verify client address; check its proxy source-IP header configuration")

// A node slot can be freed by any console credential. An account slot requires
// an account device to be revoked, even if the node still has room for owners.
var (
	ErrCredentialCapacity        = errors.New("relay has reached its device credential limit")
	ErrAccountCredentialCapacity = errors.New("this relay has no free account device slots. Resume installation once the node owner frees one, or choose another relay")
)

// transportError preserves local network/TLS/body I/O causes for logs and
// callers while presenting a concise, prefix-free message.
type transportError struct {
	route       requestRoute
	method      string
	cause       error
	readingBody bool
}

// ConnectionProblem is shared by the CLI diagnostic and localized host errors.
type ConnectionProblem string

const (
	problemTimeout     ConnectionProblem = "timeout"
	problemCertificate ConnectionProblem = "certificate"
	problemHandshake   ConnectionProblem = "handshake"
	problemDNS         ConnectionProblem = "dns"
	problemRefused     ConnectionProblem = "refused"
	problemInterrupted ConnectionProblem = "interrupted"
	problemUnreachable ConnectionProblem = "unreachable"
)

func ConnectionProblemOf(err error) ConnectionProblem {
	if proxy, ok := errors.AsType[*proxyFailure](err); ok {
		return proxy.problem
	}
	if transport, ok := errors.AsType[*transportError](err); ok {
		return transport.problem()
	}
	return ""
}

func (failure *transportError) problem() ConnectionProblem {
	switch {
	case isTimeoutError(failure.cause):
		return problemTimeout
	case isTLSCertificateError(failure.cause):
		return problemCertificate
	case isTLSHandshakeError(failure.cause):
		return problemHandshake
	case isDNSLookupError(failure.cause):
		return problemDNS
	case isConnectionRefusedError(failure.cause):
		return problemRefused
	case failure.readingBody:
		return problemInterrupted
	default:
		return problemUnreachable
	}
}

func (failure *transportError) Error() string {
	service := "relay"
	if failure.method == http.MethodPost {
		service = "console"
	}
	switch failure.problem() {
	case problemTimeout:
		return "request to " + service + " timed out"
	case problemCertificate:
		return service + " TLS certificate could not be verified"
	case problemHandshake:
		return "TLS handshake with " + service + " failed"
	case problemDNS:
		return "could not resolve " + service + " host"
	case problemRefused:
		return service + " refused the connection"
	case problemInterrupted:
		return "connection to " + service + " was interrupted"
	default:
		return "could not reach " + service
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
	LastApprovalLimit ApprovalLimit `json:"last_approval_limit,omitempty"`
	status            int
	ErrorCode         string `json:"error"`
	RetryMS           int64  `json:"retry_after_ms"`
}

// Error returns a user-facing message without an operation prefix: callers own
// operation labels (such as CLI command prefixes or desktop UI framing), matching
// every other error in this package. Known protocol codes are described in plain
// words; unknown codes are sanitized and kept visible so relay-specific reasons
// remain diagnosable.
func (failure *apiFailure) Error() string {
	if cause := failure.Unwrap(); cause != nil {
		return cause.Error()
	}
	switch failure.ErrorCode {
	case codeTemporarilyUnavailable:
		return "relay is temporarily unavailable"
	case codeAuthorizationPending:
		return "relay device approval is still pending"
	case codeSlowDown:
		return "relay is rate-limiting setup requests; try again later"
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

func (failure *apiFailure) Unwrap() error {
	switch failure.ErrorCode {
	case codeInvalidProxySource:
		return ErrInvalidProxySource
	case codeCredentialCapacity:
		return ErrCredentialCapacity
	case codeAccountCredentialCapacity:
		return ErrAccountCredentialCapacity
	}
	return nil
}

func boundedRetryDelay(retryMS int64) time.Duration {
	// Saturate untrusted milliseconds before converting to time.Duration so
	// callers receive an overflow-safe hint while each polling phase enforces
	// its own wait bound and retains the raw server hint for diagnostics.
	const maxMilliseconds = math.MaxInt64 / int64(time.Millisecond)
	milliseconds := min(max(retryMS, time.Second.Milliseconds()), maxMilliseconds)
	return time.Duration(milliseconds) * time.Millisecond
}

func (failure *apiFailure) delay() time.Duration {
	return boundedRetryDelay(failure.RetryMS)
}

func (failure *apiFailure) retryableDuring(phase setupPhase) bool {
	switch failure.ErrorCode {
	case codeSlowDown, codeTemporarilyUnavailable:
		return true
	case codeAuthorizationPending:
		// Only /claim polls for browser approval; /installed cannot advance an
		// unclaimed enrollment, so authorization_pending there is a state mismatch.
		_, waiting := phase.(awaiting)
		return waiting
	}
	return false
}

// Only these status/code pairs on the creation endpoint precede persistence.
// A code alone may also appear on an unexpected response or during polling.
func enrollmentRejectedBeforeCreation(err error) bool {
	failure, ok := errors.AsType[*apiFailure](err)
	if !ok {
		return false
	}
	switch failure.status {
	case http.StatusBadRequest:
		return failure.ErrorCode == codeInvalidName || failure.ErrorCode == codeInvalidProxySource
	case http.StatusTooManyRequests:
		return failure.ErrorCode == codeSlowDown
	default:
		return false
	}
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

func logFailure(logger *slog.Logger, message string, err error, attrs ...any) {
	if detail, ok := failureDiagnosticAttr(err); ok {
		attrs = append(attrs, detail)
	}
	logger.Info(message, attrs...)
}

func failureDiagnosticAttr(err error) (slog.Attr, bool) {
	if proxy, ok := errors.AsType[*proxyFailure](err); ok {
		return proxy.diagnostic(), true
	}
	if transport, ok := errors.AsType[*transportError](err); ok && transport.cause != nil {
		// A proxied transport can include credentials in its underlying error
		// even when the failure is beyond CONNECT.
		if transport.route == routeProxy {
			return slog.String("connection_problem", string(transport.problem())), true
		}
		return slog.Any("cause", transport.cause), true
	}
	if statusErr, ok := errors.AsType[*serverStatusError](err); ok {
		return slog.Int("http_status", statusErr.status), true
	}
	if apiErr, ok := errors.AsType[*apiFailure](err); ok {
		if code := sanitizeRemoteCode(apiErr.ErrorCode); code != "" {
			return slog.Group("", slog.Int("http_status", apiErr.status), slog.String("error_code", code)), true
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
	relayConstraint  addressConstraint
	consoleErr       error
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

func (r routedRequest) exchange(out any) error {
	ctx, method := r.req.Context(), r.req.Method
	response, err := r.client.Do(r.req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if proxy := proxyConnectFailure(err); proxy != nil {
			return proxy
		}
		if errors.Is(err, publicdial.ErrAddress) {
			return ErrPublicAddress
		}
		return &transportError{route: r.route, method: method, cause: err}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusProxyAuthRequired && requestProxy(ctx).forwardsHTTP(r.req.URL) {
		return proxyRejection(response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maximumResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &transportError{route: r.route, method: method, cause: err, readingBody: true}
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
	failure := &apiFailure{status: response.StatusCode}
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
	parsed.Path, parsed.RawPath = "/.well-known/windshare", ""
	var raw json.RawMessage
	constraint, err := run.dependencies.Network.fetchDiscovery(ctx, parsed, &raw)
	if err != nil {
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
	result.relayConstraint = constraint
	if result.Version == 1 {
		result.Node.Platform = result.Platform
	}
	if !sameRelay(address, result.RelayURL) {
		hint, ok := networkendpoint.WebSocketBaseHint(address)
		websocketEndpoint := ok && sameRelay(hint.URL(), result.RelayURL)
		return result, newRelayIdentityError(result.RelayURL, websocketEndpoint)
	}
	// Optional destinations must not veto an independently usable relay.
	// Only a pairing request needs the console rejection reason.
	if result.ConsoleURL != "" {
		if _, err := resolveDestination(address, result.ConsoleURL); err != nil {
			run.dependencies.Log.Warn("relay_console_unavailable", "relay_origin", parsed.Scheme+"://"+parsed.Host, "reason", err)
			result.consoleErr, result.ConsoleURL = err, ""
		}
	}
	if result.AccountLoginPage != "" && (result.ConsoleURL == "" || !validLoginPage(address, result.AccountLoginPage)) {
		run.dependencies.Log.Warn("relay_account_login_ignored", "relay_origin", parsed.Scheme+"://"+parsed.Host, "reason", "unsupported_origin")
		result.AccountLoginPage = ""
	}
	if result.OfferedFrontend != "" && !secureEndpoint(result.OfferedFrontend) {
		result.OfferedFrontend = ""
	}
	return result, nil
}

// Discovery is rooted at the origin, but consent identifies the full mount.
// Keep the escaped path until the discovery request is built.
// Base-URL validation runs before checking "?" so broken bases (such as empty
// or out-of-range ports or numeric hosts) keep their base diagnostic, while a
// valid base with any query suffix reports ErrDiscoveryQuery directly.
func discoveryBaseURL(address string) (*url.URL, error) {
	base, _, hasQuery := strings.Cut(address, "?")
	endpoint, err := relayconfig.NormalizeRelayURL(base)
	if err != nil {
		return nil, err
	}
	if hasQuery {
		return nil, ErrDiscoveryQuery
	}
	return networkendpoint.RelayHTTPBase(endpoint.IdentityURL)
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
	a, errA := networkendpoint.NormalizeRelay(left)
	b, errB := networkendpoint.NormalizeRelay(right)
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
	return parsed.Scheme == "https" || (parsed.Scheme == "http" && loopbackHost(parsed.Hostname()))
}
