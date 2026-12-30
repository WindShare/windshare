package proxyroute

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/windshare/windshare/core/diagnostics"
)

type Problem string

const (
	Connection     Problem = "proxy"
	Authentication Problem = "proxy_auth"
	Configuration  Problem = "proxy_config"
)

// Failure keeps proxy credentials and untrusted CONNECT text out of diagnostics.
type Failure struct {
	Problem Problem
	Status  int
	cause   error
}

func (failure *Failure) Error() string {
	switch failure.Problem {
	case Authentication:
		return "the proxy requires authentication. Check your proxy authentication method and credentials"
	case Configuration:
		return "could not use the configured proxy. Check its protocol, address and port"
	default:
		return "could not connect through the proxy. Check your network or proxy settings"
	}
}

func (failure *Failure) Unwrap() error { return failure.cause }

// RequiresAction distinguishes a rejected configuration or identity from a
// proxy that can become reachable again without changing any settings.
func (failure *Failure) RequiresAction() bool {
	return failure != nil && (failure.Problem == Configuration || failure.Problem == Authentication)
}

func (failure *Failure) AddDiagnosticFields(fields diagnostics.Fields) {
	fields["connection_problem"] = diagnostics.Text(string(failure.Problem))
	if failure.Status != 0 {
		fields["proxy_status"] = diagnostics.Int(int64(failure.Status))
	}
}

func Rejection(status int) *Failure {
	problem := Connection
	if status == http.StatusProxyAuthRequired {
		problem = Authentication
	}
	return &Failure{Problem: problem, Status: status}
}

// SharedFailure identifies a proxy problem only if every independent attempt
// reported it. A success, a target failure or no attempts is inconclusive.
func SharedFailure(attempts []error) *Failure {
	var shared *Failure
	for _, err := range attempts {
		failure := OnlyFailure(err)
		if failure == nil || shared != nil && shared.Problem != failure.Problem {
			return nil
		}
		shared = failure
	}
	return shared
}

// OnlyFailure follows single-route wrappers but requires agreement at every
// fan-in. errors.As on a joined error would let one proxy blame every route.
func OnlyFailure(err error) *Failure {
	for err != nil {
		switch cause := err.(type) { //nolint:errorlint // Inspect one level at a time to preserve sibling evidence.
		case *Failure:
			return cause
		case interface{ Unwrap() []error }:
			return SharedFailure(cause.Unwrap())
		}
		err = errors.Unwrap(err)
	}
	return nil
}

// ConnectFailure recognizes errors before the destination TLS handshake.
func ConnectFailure(err error) *Failure {
	if failure, ok := errors.AsType[*Failure](err); ok {
		return failure
	}
	op, ok := errors.AsType[*net.OpError](err)
	if !ok {
		return nil
	}
	problem := Connection
	switch op.Op {
	case "proxyconnect":
		_, header := errors.AsType[tls.RecordHeaderError](op.Err)
		_, alert := errors.AsType[tls.AlertError](op.Err)
		if header || alert || errors.Is(op.Err, http.ErrSchemeMismatch) {
			problem = Configuration
		}
	case "socks connect":
		if op.Err != nil {
			// Both Go SOCKS implementations expose negotiation failures without sentinels.
			reason := op.Err.Error()
			switch reason {
			case "no acceptable authentication methods", "username/password authentication failed", "invalid username/password":
				problem = Authentication
			default:
				if strings.HasPrefix(reason, "unsupported authentication method ") {
					problem = Authentication
				} else if strings.HasPrefix(reason, "unexpected protocol version ") {
					problem = Configuration
				}
			}
		}
	default:
		return nil
	}
	return &Failure{Problem: problem, cause: err}
}
