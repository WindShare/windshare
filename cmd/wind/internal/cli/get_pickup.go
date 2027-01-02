package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
)

type pickupClient interface {
	Pickup(context.Context, engine.PickupRequest) error
}

type acquireAccess func(context.Context, pickupClient, engine.OutputFactory) (link.Link, error)

type receiveSource interface {
	prepare(engine.ConnectivityPolicy) (networkPolicy, acquireAccess)
}

type linkSource struct{ capability link.Link }

func (s linkSource) prepare(connectivity engine.ConnectivityPolicy) (networkPolicy, acquireAccess) {
	return receiveNetworkPolicy(s.capability, connectivity), func(context.Context, pickupClient, engine.OutputFactory) (link.Link, error) {
		return s.capability, nil
	}
}

type pickupSource struct {
	frontend string
	code     pairing.Code
}

// An unquoted paste of the sender's display may arrive as separate
// arguments. Only accept that exact spelling across argument boundaries.
func acceptPickupGroups(option *command.OptionalValue, rest []string) bool {
	if len(rest) == 0 {
		return true
	}
	if !option.Supplied {
		return false
	}
	display := option.Value + " " + strings.Join(rest, " ")
	code, err := pairing.ParseCode(display)
	if err != nil || code.Display() != display {
		return false
	}
	option.Value = display
	return true
}

func (s pickupSource) prepare(connectivity engine.ConnectivityPolicy) (networkPolicy, acquireAccess) {
	// Only the authenticated capability can tell us if this transfer needs
	// aliases or ICE. Discovery must not start unrelated background probes.
	ready := make(chan networkdirectory.RefreshMode, 1)
	policy := networkPolicy{disableCommunity: true, skipFrontendProbes: true, refreshAfter: ready}
	return policy, func(ctx context.Context, client pickupClient, factory engine.OutputFactory) (link.Link, error) {
		defer close(ready)
		if err := checkPickupDestination(ctx, factory); err != nil {
			return link.Link{}, errors.Join(errPickupDestination, err)
		}
		var retained link.Link
		err := client.Pickup(ctx, engine.PickupRequest{
			Frontend: s.frontend, Code: s.code,
			Accept: func(capability link.Link) bool {
				if ctx.Err() != nil || retained.ReadSecret != nil {
					return false
				}
				retained = capability
				return true
			},
		})
		if err != nil {
			clear(retained.ReadSecret)
			return link.Link{}, err
		}
		ready <- receiveNetworkPolicy(retained, connectivity).directoryRefresh
		return retained, nil
	}
}

var errPickupDestination = errors.New("pickup destination unavailable")

// A bad local path must not spend a one-time code. This preflight
// cannot own any checkpoint. StartReceive binds the real recovery scope
// after pickup and checks the destination again in case it changed.
func checkPickupDestination(ctx context.Context, factory engine.OutputFactory) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	authority, err := factory.NewOutputAuthority(engine.OutputConfig{})
	if authority == nil {
		return errors.Join(err, errPickupDestination)
	}
	if err == nil {
		err = authority.PrepareDestination(ctx)
	}
	return errors.Join(err, authority.Close())
}

func (a *App) parsePickup(ctx context.Context, flags *command.FlagSet, values *receiveFlagValues) (pickupSource, requestParseOutcome) {
	front := values.frontURL
	if !flags.WasSet("front-url") && a.inspectShareConfig != nil {
		saved, err := a.inspectShareConfig()
		if err != nil {
			a.writeCompleteLine("get: %s", savedConfigurationFailure(err))
			if relayconfig.IsUsageError(err) {
				return pickupSource{}, requestParseUsageFailure
			}
			return pickupSource{}, requestParseInternalFailure
		}
		front = saved.FrontURL
	}
	if front != "" || flags.WasSet("front-url") {
		if err := relayconfig.ValidateFrontURL(front); err != nil {
			a.writeCompleteLine("get: --front-url: %s", err)
			return pickupSource{}, requestParseUsageFailure
		}
	}
	code, err := a.readPickupCode(ctx, values.code)
	if ctx.Err() != nil {
		a.writeCompleteLine("get: cancelled")
		return pickupSource{}, requestParseCancelled
	}
	if errors.Is(err, pairing.ErrInvalidCode) {
		a.writeCompleteLine("get: enter a 9-digit pickup code")
		return pickupSource{}, requestParseUsageFailure
	}
	if err != nil {
		a.writeCompleteLine("get: could not read the pickup code")
		return pickupSource{}, requestParseInternalFailure
	}
	if front == "" {
		network, err := a.ensureNetwork()
		if err != nil || network == nil || network.LinkHost == "" {
			a.writeCompleteLine("get: no default pickup website available. Specify --front-url")
			return pickupSource{}, requestParseInternalFailure
		}
		front = network.LinkHost
	}
	return pickupSource{frontend: front, code: code}, requestParseReady
}

func (a *App) readPickupCode(ctx context.Context, option command.OptionalValue) (pairing.Code, error) {
	if option.Supplied {
		return engine.ParsePickupCode(option.Value)
	}
	if a.Stdin == nil {
		return pairing.Code{}, commandinput.ErrInputUnavailable
	}
	if terminal, ok := a.Stdin.(*os.File); ok && term.IsTerminal(int(terminal.Fd())) {
		secret, err := commandinput.ReadTerminalPassword(ctx, terminal, func() error {
			return a.stderrLines().WritePrompt(ctx, "Pickup code:")
		})
		defer clear(secret)
		if err != nil {
			return pairing.Code{}, err
		}
		return engine.ParsePickupCode(string(secret))
	}
	// A redirected line may end at EOF. Never accept a truncated prefix.
	const maxCodeLine = 256
	line, err := commandinput.ReadLine(ctx, bufio.NewReader(io.LimitReader(a.Stdin, maxCodeLine+1)))
	if err != nil && !errors.Is(err, io.EOF) {
		return pairing.Code{}, err
	}
	if len(line) > maxCodeLine {
		return pairing.Code{}, pairing.ErrInvalidCode
	}
	return engine.ParsePickupCode(line)
}

func (runtime *commandRuntime) failPickup(err error) int {
	exit, failure := ExitNetwork, engine.FailureNetworkUnavailable
	message := "Could not connect to the pickup service. Check your connection and try again."
	switch {
	case errors.Is(err, engine.ErrPickupUncertain):
		message = "Pickup was interrupted. The one-time code may have been used. Check with the sender."
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		exit, failure, message = ExitFailure, engine.FailureCanceled, "Pickup cancelled."
	case errors.Is(err, errPickupDestination):
		exit, failure, message = ExitFailure, engine.FailureDestinationBinding, "Cannot use the output directory. Check -o before picking up the share."
	case errors.Is(err, engine.ErrPickupRefused):
		exit, failure, message = ExitUsage, engine.FailureCapabilityInvalid, "Invalid or expired pickup code. Check the code and website with the sender."
	case errors.Is(err, engine.ErrPairingService):
		message = "Pickup is unavailable on this website. Check --front-url or ask for a share link."
	case errors.Is(err, engine.ErrPairingBusy):
		message = "The pickup service is busy. Try again shortly."
	case errors.Is(err, engine.ErrPickupBlocked):
		exit, failure, message = ExitFailure, engine.FailureUnexpected, "Could not accept the pickup."
	}
	runtime.StageCommandFailureWithOverride(exit, engine.Failure{Code: failure}, message)
	return exit
}
