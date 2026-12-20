package relaysetup

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/urlhost"
)

// Consent is remembered per relay mount, but covers the entire console origin.
type ConsoleConfirmation struct {
	RelayBaseURL  string `json:"relay_base_url"`
	ConsoleOrigin string `json:"console_origin"`
	DeviceName    string `json:"device_name"`
}

type ConfirmConsole func(context.Context, ConsoleConfirmation) error

var (
	ErrConsoleConfirmation = errors.New("confirm the relay's separate console before pairing")
	ErrInvalidDestination  = errors.New("use a public HTTPS console, a same-origin console, or matching schemes on loopback")
	ErrPublicAddress       = errors.New("the console requires a public HTTPS address. Check your network or use an existing access key")
	ErrConsoleProxy        = errors.New("the configured proxy prevents verifying the console's public address. Use a direct connection or add the relay with an existing access key")
	errInvalidConsoleGrant = errors.New("an explicit console requires browser pairing and a public HTTPS or loopback origin")
	ErrConsoleMismatch     = errors.New("relay console differs from the explicitly approved origin")
)

// ParseConsoleOrigin normalizes an explicit grant with the same rules as
// the discovered console. A path would imply a narrower grant than we enforce.
func ParseConsoleOrigin(raw string) (string, error) {
	if u, err := url.Parse(raw); err == nil && loopbackHost(u.Hostname()) && secureEndpoint(raw) && (u.EscapedPath() == "" || u.EscapedPath() == "/") {
		return urlhost.Origin(u)
	}
	origin, err := (publicdial.Policy{}).Origin(raw)
	if err != nil {
		return "", err
	}
	return origin.String(), nil
}

func loopbackHost(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

type destination struct {
	relayBaseURL string
	relayOrigin  string
	origin       string
	loopback     bool
}

func (d destination) delegated() bool { return d.relayOrigin != d.origin }

// Separate loopback listeners still have distinct origins for console consent.
// Only a relay explicitly addressed on loopback may offer a local destination.
func (d destination) publicDelegation() bool { return d.delegated() && !d.loopback }

func (d destination) requiredGrant() string {
	if d.delegated() {
		return d.origin
	}
	return ""
}

func resolveDestination(relay, target string) (destination, error) {
	base, err := discoveryBaseURL(relay)
	if err != nil {
		return destination{}, ErrInvalidDestination
	}
	relayBaseURL := base.String()
	if !secureEndpoint(relayBaseURL) || !secureEndpoint(target) {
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
	d := destination{
		relayBaseURL: relayBaseURL,
		relayOrigin:  relayOrigin,
		origin:       origin,
		loopback:     base.Scheme == u.Scheme && loopbackHost(base.Hostname()) && loopbackHost(u.Hostname()),
	}
	if d.publicDelegation() {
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
	if err := request.checkConsole(d); err != nil {
		return err
	}
	public := d.requiresPublicDial(pending.RelayConstraint)
	run.dependencies.Log.Info("relay_console_route", "operation_id", pending.OperationID,
		"delegated", d.delegated(), "public_dial", public)
	// Do not ask for consent or reserve a pairing slot for a blocked route.
	if public {
		if _, _, err := run.dependencies.consoleRequest(ctx, pending.claimAuthority, d, "", nil); err != nil {
			return err
		}
	}
	if !d.delegated() {
		return nil
	}
	var source string
	switch {
	case request.TrustedConsoleOrigin != "":
		source = "explicit"
	case saved.ConsoleApprovals.Allows(pending.RelayURL, d.origin):
		source = "remembered"
	default:
		source = "interactive"
		run.dependencies.Log.Info("relay_console_confirmation_requested", "operation_id", pending.OperationID,
			"relay_origin", d.relayOrigin, "console_origin", d.origin)
		if request.ConfirmConsole == nil {
			return ErrConsoleConfirmation
		}
		prompt := ConsoleConfirmation{RelayBaseURL: d.relayBaseURL, ConsoleOrigin: d.origin, DeviceName: pending.DeviceName}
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

func (authority claimAuthority) consoleDestination() (destination, error) {
	d, err := resolveDestination(authority.RelayURL, authority.ConsoleURL)
	if err != nil {
		return destination{}, err
	}
	if authority.RelayConstraint != userNetwork && authority.RelayConstraint != publicOnly {
		return destination{}, ErrInvalidDestination
	}
	if authority.ApprovedConsoleOrigin != d.requiredGrant() {
		return destination{}, ErrConsoleConfirmation
	}
	return d, nil
}

// Only a same-origin request inherits the relay's discovery route.
func (d destination) requiresPublicDial(relay addressConstraint) bool {
	return d.publicDelegation() || (!d.delegated() && relay == publicOnly)
}
