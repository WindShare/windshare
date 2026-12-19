package relaysetup

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/urlhost"
)

// ConsoleConfirmation is a decision about one origin, before any device
// information or recoverable enrollment is published.
type ConsoleConfirmation struct {
	RelayOrigin   string `json:"relay_origin"`
	ConsoleOrigin string `json:"console_origin"`
	DeviceName    string `json:"device_name"`
}

type ConfirmConsole func(context.Context, ConsoleConfirmation) error

var (
	ErrConsoleConfirmation = errors.New("confirm the relay's separate console before pairing")
	ErrInvalidDestination  = errors.New("use a public HTTPS console or the same scheme, host and port as the relay for a local console")
	ErrPublicAddress       = errors.New("the console did not resolve to a public address. For a local console, use the same origin as the relay")
	ErrDirectConsole       = errors.New("public console pairing needs a direct HTTPS connection without an environment proxy")
	errInvalidConsoleGrant = errors.New("an explicit console requires browser pairing and a public HTTPS origin")
	ErrConsoleMismatch     = errors.New("relay console differs from the explicitly approved origin")
)

// ParseConsoleOrigin normalizes an explicit grant with the same rules as
// the discovered console. A path would imply a narrower grant than we enforce.
func ParseConsoleOrigin(raw string) (string, error) {
	origin, err := (publicdial.Policy{}).Origin(raw)
	if err != nil {
		return "", err
	}
	return origin.String(), nil
}

type destination struct {
	relayOrigin string
	origin      string
}

func (d destination) delegated() bool { return d.relayOrigin != d.origin }

func (d destination) requiredGrant() string {
	if d.delegated() {
		return d.origin
	}
	return ""
}

// A private address is only in scope when the user selected that exact
// origin. In particular, changing ports is a delegation even on localhost.
func resolveDestination(relay, target string) (destination, error) {
	base, err := discoveryBaseURL(relay)
	if err != nil || !secureEndpoint(base.String()) || !secureEndpoint(target) {
		return destination{}, ErrInvalidDestination
	}
	relayOrigin, err := urlhost.Origin(base)
	if err != nil {
		return destination{}, ErrInvalidDestination
	}
	u, _ := url.Parse(target)
	origin, err := urlhost.Origin(u)
	if err != nil {
		return destination{}, ErrInvalidDestination
	}
	d := destination{relayOrigin: relayOrigin, origin: origin}
	if d.delegated() {
		if _, err := (publicdial.Policy{}).RelayOrigin(target); err != nil {
			return destination{}, ErrInvalidDestination
		}
	}
	return d, nil
}

func validLoginPage(relay, page string) bool {
	if page == "" {
		return true
	}
	_, err := resolveDestination(relay, page)
	return err == nil
}

// An explicit choice constrains this invocation, including work adopted from
// another process. Remembered consent only removes the need for a prompt.
func (request Request) checkConsole(d destination) error {
	if request.TrustedConsoleOrigin != "" && request.TrustedConsoleOrigin != d.origin {
		return fmt.Errorf("%w (expected %s, got %s)", ErrConsoleMismatch, request.TrustedConsoleOrigin, d.origin)
	}
	return nil
}

func (request Request) checkSavedConsole(authority claimAuthority) error {
	d, err := authority.consoleDestination()
	if err != nil {
		return err
	}
	return request.checkConsole(d)
}

func (run *workflow) authorizeConsole(ctx context.Context, saved Snapshot, pending *PendingSetup, request Request) error {
	d, err := resolveDestination(pending.RelayURL, pending.ConsoleURL)
	if err != nil {
		return err
	}
	if err := request.checkConsole(d); err != nil || !d.delegated() {
		return err
	}
	var source string
	switch {
	case request.TrustedConsoleOrigin != "":
		source = "explicit"
	case saved.ApprovedConsoleOrigin(pending.RelayURL, pending.ConsoleURL) == d.origin:
		source = "remembered"
	default:
		source = "interactive"
		run.dependencies.Log.Info("relay_console_confirmation_requested", "operation_id", pending.OperationID,
			"relay_origin", d.relayOrigin, "console_origin", d.origin)
		if request.ConfirmConsole == nil {
			return ErrConsoleConfirmation
		}
		prompt := ConsoleConfirmation{RelayOrigin: d.relayOrigin, ConsoleOrigin: d.origin, DeviceName: pending.DeviceName}
		if err := request.ConfirmConsole(ctx, prompt); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pending.ApprovedConsoleOrigin = d.origin
	run.dependencies.Log.Info("relay_console_confirmed", "operation_id", pending.OperationID, "console_origin", d.origin, "source", source)
	return nil
}

// A public discovery must stay public across reconnects and process restarts.
// Explicit local deployments retain the normal transport for their own origin.
func traceDiscovery(ctx context.Context, public *atomic.Bool) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if addr, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok && (publicdial.Policy{}).Permits(addr.AddrPort().Addr()) {
			public.Store(true)
		}
	}})
}

func (authority claimAuthority) consoleDestination() (destination, error) {
	d, err := resolveDestination(authority.RelayURL, authority.ConsoleURL)
	if err != nil {
		return destination{}, err
	}
	if authority.ApprovedConsoleOrigin != d.requiredGrant() {
		return destination{}, ErrConsoleConfirmation
	}
	return d, nil
}

// All device traffic, including a deferred cancellation, goes through the
// same decision. An origin check alone cannot constrain a later DNS answer.
func (run *workflow) post(ctx context.Context, authority claimAuthority, action string, body, out any) error {
	d, err := authority.consoleDestination()
	if err != nil {
		return err
	}
	client := run.dependencies.HTTP
	public := d.delegated() || authority.PublicDiscovery
	if public {
		client = run.dependencies.PublicHTTP
	}
	address := strings.TrimRight(authority.ConsoleURL, "/") + "/api/enrollments" + action
	err = call(ctx, client, http.MethodPost, address, body, out)
	if transport, ok := errors.AsType[*transportError](err); public && ok && !transport.readingBody &&
		!isTLSCertificateError(transport.cause) && !isTLSHandshakeError(transport.cause) {
		return fmt.Errorf("%w (%w)", transport, ErrDirectConsole)
	}
	return err
}
