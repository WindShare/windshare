package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/serviceauthority"
)

const (
	registrationPath      = "/v1/accounts"
	registrationEmailPath = registrationPath + "/email"
)

var (
	errRegistrationSending   = errors.New("registration email in flight")
	errRegistrationAvailable = errors.New("automatic registration available")
	errRegistrationIssued    = errors.New("registration credential already issued")
)

// Only a decoded authority refusal is evidence about access. A cached fault
// or an error from the transport cannot establish a new denial.
func authorityDenial(err error) *fault {
	if remoteOutcome(err) != Rejected {
		return nil
	}
	refusal, ok := errors.AsType[*fault](err)
	if !ok || refusal.Kind != "denied" || refusal.Reason == "" {
		return nil
	}
	// Only refusals of the caller's identity apply across operations. A
	// mailbox conflict or a sibling credential error belongs to one command.
	switch refusal.code() {
	case FailureAccountBlocked, FailureCredentialRevoked, FailureInvalidDeviceCredential, FailureUnknownAccount, FailureDenied:
		return refusal
	default:
		return nil
	}
}

// The HTTP status is part of the wire contract. Only recognized pairs can
// trigger recovery actions or change the local account state.
var authorityFaults = map[string]struct {
	status int
	code   FailureCode
}{
	"invalid":                    {http.StatusBadRequest, FailureInvalidInput},
	"invalid_nickname":           {http.StatusBadRequest, FailureInvalidNickname},
	"invalid_email":              {http.StatusBadRequest, FailureInvalidEmail},
	"unsupported_email":          {http.StatusBadRequest, FailureUnsupportedEmail},
	"email_code_incorrect":       {http.StatusBadRequest, FailureEmailCodeIncorrect},
	"email_code_rejected":        {http.StatusBadRequest, FailureEmailCodeRejected},
	"denied":                     {http.StatusForbidden, FailureDenied},
	"verification":               {http.StatusPreconditionRequired, FailureServiceResponse},
	"rate_limited":               {http.StatusTooManyRequests, FailureRateLimited},
	"nickname_cooldown":          {http.StatusTooManyRequests, FailureNicknameCooldown},
	"registration_unavailable":   {http.StatusServiceUnavailable, FailureRegistrationUnavailable},
	"email_delivery_refused":     {http.StatusBadRequest, FailureEmailDeliveryRefused},
	"email_delivery_unavailable": {http.StatusServiceUnavailable, FailureEmailDeliveryUnavailable},
	"email_delivery_timeout":     {http.StatusGatewayTimeout, FailureEmailDeliveryTimeout},
}

// Keep the original cause available to errors.As, while snapshots and logs
// that stringify a request failure get no host, proxy or URL.
type requestFailure struct{ cause error }

func (failure *requestFailure) Unwrap() error { return failure.cause }
func (failure *requestFailure) Error() string {
	if issue := describeConnectionIssue(failure.cause); issue != "" {
		return "account request failed: " + string(issue)
	}
	return "account request failed"
}

// HTTPStatusError keeps the status useful without including response bodies or URLs.
type HTTPStatusError int

func (status HTTPStatusError) Error() string { return fmt.Sprintf("authority HTTP %d", status) }

func (service *Service) call(ctx context.Context, route, bearer string, input, output any) error {
	return service.callWithTimeout(ctx, route, bearer, input, output, RequestTimeout)
}

func (service *Service) callWithTimeout(ctx context.Context, route, bearer string, input, output any, timeout time.Duration) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	requestContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	traceContext, submission := traceSubmission(requestContext, service.config.Client)
	request, err := http.NewRequestWithContext(traceContext, http.MethodPost,
		strings.TrimRight(service.config.URL, "/")+route, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if err := requestContext.Err(); err != nil {
		return err
	}
	response, err := service.config.Client.Do(request)
	if err != nil {
		return submission.failure(requestContext, err)
	}
	defer response.Body.Close()
	data, err = io.ReadAll(io.LimitReader(response.Body, serviceauthority.MaximumResponseBytes+1))
	if err != nil {
		if requestCanceled(requestContext, err) {
			return Unconfirmed.failure(context.Canceled)
		}
		return Unconfirmed.failure(&requestFailure{cause: err})
	}
	if len(data) > serviceauthority.MaximumResponseBytes {
		return Unconfirmed.failure(serviceauthority.ErrFormat)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return decodeAuthorityFault(route, response.StatusCode, data)
	}
	if err := json.Unmarshal(data, output); err != nil {
		return Unconfirmed.failure(fmt.Errorf("%w: %w", serviceauthority.ErrFormat, err))
	}
	return nil
}

// Only this client guarantees that a second connection belongs to the same
// round trip. A redirect could follow an already delivered account change.
type authorityClient struct{ http.Client }

func newAuthorityClient(transport http.RoundTripper) *authorityClient {
	return &authorityClient{http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

const (
	connectionUnobserved uint32 = iota
	acquiringConnection
	connectionAcquired
)

type submissionTrace struct{ phase atomic.Uint32 }

func traceSubmission(ctx context.Context, client HTTPClient) (context.Context, *submissionTrace) {
	// An injected Do may trace only its last hop. Even a dial failure on
	// that hop cannot rule out a previous submission.
	if _, ok := client.(*authorityClient); !ok {
		return ctx, nil
	}
	// net/http only retries our non-idempotent POST when safe to replay.
	// A stale pooled connection can fail with zero bytes written even
	// after WroteRequest has reported success into the write buffer.
	s := &submissionTrace{}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { s.phase.Store(acquiringConnection) },
		GotConn: func(httptrace.GotConnInfo) { s.phase.Store(connectionAcquired) },
	}), s
}

func (s *submissionTrace) failure(ctx context.Context, err error) error {
	if requestCanceled(ctx, err) {
		err = context.Canceled
	} else {
		err = &requestFailure{cause: err}
	}
	if s != nil {
		switch s.phase.Load() {
		case acquiringConnection:
			return err
		case connectionUnobserved:
			// The built-in transport can reject proxy settings before
			// net/http starts acquiring a connection. Silence alone proves nothing.
			if proxy := proxyroute.OnlyFailure(err); proxy != nil && proxy.Problem == proxyroute.Configuration {
				return err
			}
		}
	}
	return Unconfirmed.failure(err)
}

// Callers can inspect context.Cause on their own context. Propagating it
// here could import a different request's proxy failure or account change.
func requestCanceled(ctx context.Context, err error) bool {
	return errors.Is(ctx.Err(), context.Canceled) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.Cause(ctx)))
}

func decodeAuthorityFault(route string, status int, data []byte) error {
	var failure fault
	if json.Unmarshal(data, &failure) != nil {
		return Unconfirmed.failure(HTTPStatusError(status))
	}
	// Only the authority's explicit edge rejection rules out execution. A
	// proxy-generated 415 alone cannot settle a pending account change.
	if status == http.StatusUnsupportedMediaType && failure.Kind == "json_required" {
		return Rejected.failure(HTTPStatusError(status))
	}
	if route == registrationPath && status == http.StatusPreconditionRequired && failure.Kind == "registration_available" {
		return Rejected.failure(errRegistrationAvailable)
	}
	if route == registrationPath && status == http.StatusConflict && failure.Kind == "registration_sending" {
		return Rejected.failure(errRegistrationSending)
	}
	// Only the registration endpoint can retire an answer as obsolete.
	if route == registrationPath && status == http.StatusConflict && failure.Kind == "registration_changed" {
		return Rejected.failure(errSetupChanged)
	}
	// This conflict concerns a setup, never a profile email or a login.
	if route == registrationEmailPath && status == http.StatusConflict && failure.Kind == "registration_issued" {
		return Rejected.failure(errRegistrationIssued)
	}
	if spec, known := authorityFaults[failure.Kind]; known && spec.status == status {
		return Rejected.failure(&failure)
	}
	return Unconfirmed.failure(HTTPStatusError(status))
}

type ConnectionIssue string

const (
	ConnectionProxy            ConnectionIssue = ConnectionIssue(proxyroute.Connection)
	ConnectionProxyAuth        ConnectionIssue = ConnectionIssue(proxyroute.Authentication)
	ConnectionProxyCertificate ConnectionIssue = ConnectionIssue(proxyroute.Certificate)
	ConnectionProxyConfig      ConnectionIssue = ConnectionIssue(proxyroute.Configuration)
	ConnectionDNS              ConnectionIssue = "dns"
	ConnectionTLS              ConnectionIssue = "tls_certificate"
	ConnectionTimeout          ConnectionIssue = "timeout"
	ConnectionRefused          ConnectionIssue = "refused"
)

// Account snapshots retain only safe fields. Restore the transport decision
// without retaining the original request or its credentials.
func (issue ConnectionIssue) proxyFailure() *proxyroute.Failure {
	switch issue {
	case ConnectionProxyAuth, ConnectionProxyCertificate, ConnectionProxyConfig, ConnectionProxy:
		return &proxyroute.Failure{Problem: proxyroute.Problem(issue)}
	default:
		return nil
	}
}

// Proxy and DNS operations can themselves time out or be refused. Report the
// most specific failing step without exposing hosts, URLs or proxy credentials.
func describeConnectionIssue(err error) ConnectionIssue {
	if proxy := proxyroute.ConnectFailure(err); proxy != nil {
		return ConnectionIssue(proxy.Problem)
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return ConnectionDNS
	}
	if proxyroute.IsCertificateError(err) {
		return ConnectionTLS
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() || errors.Is(err, context.DeadlineExceeded) {
		return ConnectionTimeout
	}
	const winConnectionRefused syscall.Errno = 10061 // WSAECONNREFUSED
	if errors.Is(err, syscall.ECONNREFUSED) || runtime.GOOS == "windows" && errors.Is(err, winConnectionRefused) {
		return ConnectionRefused
	}
	return ""
}
