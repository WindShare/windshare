package cli

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

type shareRequest struct {
	idlePolicy   engine.ShareIdlePolicy
	paths        []string
	relayIntent  relayprofile.Intent
	turnServices []relayconfig.TURNService
	link         shareLinkPresentation
	pickup       engine.PairingMode
	chunkSize    uint32
	observation  observationOptions
}

const shareHelpSynopsis = "share <path...> [options]"

type shareFlagValues struct {
	idleTimeout    *time.Duration
	relayURLs      []string
	blockSize      uint32
	splitKey       bool
	code           bool
	reusableCode   bool
	frontURL       string
	configuredOnly bool
	browserTrace   bool
	observation    observationOptions
}

// newShareFlagSet builds the share FlagSet shared by argument parsing and
// "wind help share" so help rendering cannot drift from or trigger request I/O.
func newShareFlagSet() (*command.FlagSet, *shareFlagValues, error) {
	flags := command.NewFlagSet("share")
	values := &shareFlagValues{}
	flags.Func(command.Option{
		Name: "relay", Placeholder: "url", Usage: "override saved relay selection; repeat to use multiple relays",
	}, func(value string) error {
		if value == "" {
			return command.OptionError("--relay URL must not be empty")
		}
		if slices.Contains(values.relayURLs, value) {
			return nil
		}
		if len(values.relayURLs) >= relayprofile.MaximumEndpoints {
			return command.OptionError(relayconfig.ErrTooManyRelays.Error())
		}
		values.relayURLs = append(values.relayURLs, value)
		return nil
	})
	flags.Func(command.Option{
		Name: "idle-timeout", Placeholder: "duration",
		Usage: "stop after inactivity (e.g. 30m or 24h). Public limits apply up to 72h. Configured relays alone default to 0 (unlimited)",
	}, func(value string) error {
		timeout, err := time.ParseDuration(value)
		if err != nil || timeout < 0 {
			return command.OptionError("--idle-timeout needs a nonnegative duration such as 30m or 6h")
		}
		values.idleTimeout = &timeout
		return nil
	})
	flags.Func(command.Option{
		Name: "block-size", Placeholder: "bytes",
		Usage: fmt.Sprintf("file-local block size in bytes; 0 uses the default, otherwise a power of two from %d to %d",
			catalog.MinChunkSize, catalog.MaxChunkSize),
	}, func(value string) error {
		parsed, err := parseBlockSize(value)
		if err != nil {
			return err
		}
		values.blockSize = parsed
		return nil
	})
	flags.BoolVar(&values.splitKey, false, command.Option{Name: "split-key", Usage: "print a bare link and separate key string"})
	flags.BoolVar(&values.code, false, command.Option{Name: "code", Usage: "issue a temporary code granting one session full link access, even with --split-key"})
	flags.BoolVar(&values.reusableCode, false, command.Option{Name: "reusable-code", Usage: "allow repeated pickups while sharing, with full link access (exclusive with --code)"})
	flags.StringVar(&values.frontURL, "", command.Option{
		Name: "front-url", Placeholder: "url", Usage: "override the saved frontend base URL for this share",
	})
	flags.BoolVar(&values.configuredOnly, false, command.Option{Name: "configured-relays-only", Usage: "use only configured relays for this share"})
	flags.BoolVar(&values.browserTrace, false, command.Option{Name: "browser-trace", Usage: "enable browser diagnostics when the generated link is opened"})
	if err := bindObservationOptions(flags, &values.observation); err != nil {
		return nil, nil, err
	}
	return flags, values, nil
}

func (a *App) writeShareHelp() {
	flags, _, err := newShareFlagSet()
	if err != nil {
		return
	}
	command.WriteFlagHelp(a.stderrLines(), flags, shareHelpSynopsis)
}

func (a *App) parseShareRequest(args []string) (shareRequest, requestParseOutcome) {
	flags, values, err := newShareFlagSet()
	if err != nil {
		a.writeCompleteLine("share: observation options are unavailable")
		return shareRequest{}, requestParseInternalFailure
	}
	paths, err := command.ParseInterleaved(flags, args)
	if parse := a.projectFlagParse(flags, shareHelpSynopsis, err); parse != requestParseReady {
		return shareRequest{}, parse
	}
	if err := values.observation.validate(); err != nil {
		a.writeCompleteLine("share: %s", observationOptionDiagnostic(err))
		return shareRequest{}, requestParseUsageFailure
	}
	if len(paths) == 0 {
		a.writeCompleteLine("share: at least one path is required")
		return shareRequest{}, requestParseUsageFailure
	}
	var pickup engine.PairingMode
	switch {
	case values.code && values.reusableCode:
		a.writeCompleteLine("share: choose either --code or --reusable-code")
		return shareRequest{}, requestParseUsageFailure
	case values.code:
		pickup = engine.SinglePickup
	case values.reusableCode:
		pickup = engine.ReusablePickup
	}
	// The process entry point supplies personal configuration. Embedded callers
	// and tests must not acquire authority from the developer's machine implicitly.
	var saved relayconfig.Config
	if a.loadShareConfig != nil {
		var err error
		saved, err = a.loadShareConfig()
		if err != nil {
			a.writeCompleteLine("share: %s", savedConfigurationFailure(err))
			if relayconfig.IsUsageError(err) {
				return shareRequest{}, requestParseUsageFailure
			}
			return shareRequest{}, requestParseInternalFailure
		}
	}
	frontend, err := shareFrontend(flags, values.frontURL, saved.FrontURL)
	if err != nil {
		a.writeCompleteLine("share: %s", err)
		return shareRequest{}, requestParseUsageFailure
	}
	effective := saved
	if values.configuredOnly {
		effective.ConfiguredOnly = true
	}
	intent, err := relayconfig.ShareIntent(effective, values.relayURLs)
	if err != nil {
		a.writeCompleteLine("share: %s", shareRelaySelectionFailure(err, saved, values.configuredOnly))
		return shareRequest{}, requestParseUsageFailure
	}
	var idlePolicy engine.ShareIdlePolicy
	if values.idleTimeout != nil {
		idlePolicy, err = engine.RequestedShareIdlePolicy(*values.idleTimeout, intent)
		if err != nil {
			a.writeCompleteLine("share: --idle-timeout must be greater than 0 and at most 72h when public relays are enabled")
			return shareRequest{}, requestParseUsageFailure
		}
	}
	return shareRequest{
		idlePolicy: idlePolicy,
		pickup:     pickup,
		paths:      paths, relayIntent: intent, turnServices: saved.TURNServices,
		link:      shareLinkPresentation{frontURL: frontend, splitKey: values.splitKey, browserTrace: values.browserTrace},
		chunkSize: values.blockSize, observation: values.observation,
	}, requestParseReady
}

func shareRelaySelectionFailure(err error, saved relayconfig.Config, configuredOnlyFlag bool) string {
	switch {
	case errors.Is(err, relayconfig.ErrRelayReauthorization):
		return relayconfig.ErrRelayReauthorization.Error()
	case errors.Is(err, relayconfig.ErrRelayURL):
		return relayconfig.SafeValidationMessage(err)
	case errors.Is(err, relayconfig.ErrDuplicateRelayIdentity):
		return relayconfig.ErrDuplicateRelayIdentity.Error()
	case errors.Is(err, relayconfig.ErrTooManyRelays):
		return relayconfig.ErrTooManyRelays.Error()
	case errors.Is(err, relayprofile.ErrCandidatesRequired):
		return missingRelayCandidatesGuidance(saved, configuredOnlyFlag)
	default:
		return humanoutput.ConfigureRelaysGuidance
	}
}

// missingRelayCandidatesGuidance points at the setting that actually blocks the
// share. Saved relay settings need relay add or enable, not a config import
// that would replace saved credentials, relay mode, and preferences.
func missingRelayCandidatesGuidance(saved relayconfig.Config, configuredOnlyFlag bool) string {
	var policy, alternatives string
	switch {
	case saved.ConfiguredOnly && configuredOnlyFlag:
		policy = "relay mode is selected and --configured-relays-only is set"
		alternatives = ", or pass --relay for this share"
	case saved.ConfiguredOnly:
		policy = "relay mode is selected"
		alternatives = ", run " + command.Name + " relay mode automatic, or pass --relay for this share"
	case configuredOnlyFlag:
		policy = "--configured-relays-only uses only enabled saved relays"
		alternatives = ", or pass --relay for this share"
	default:
		return humanoutput.ConfigureRelaysGuidance
	}
	if len(saved.Profiles) == 0 {
		return policy + ", but no relay is saved; add one with " + command.Name + " relay add <url>" + alternatives
	}
	return policy + ", but no saved relay is enabled; check " + command.Name + " relay list and enable one with " + command.Name + " relay enable <url>" + alternatives
}

var errBlockSizeNotDecimal = errors.New("must be a decimal integer")

// parseBlockSize parses a decimal byte count and validates suite boundaries in
// one step so every --block-size occurrence is checked consistently at parse
// time. Validating decimal digits up front avoids flag.Int64's base-0 octal
// trap and strconv.ParseUint's early range return on trailing non-digits.
func parseBlockSize(value string) (uint32, error) {
	digits := value
	negative := false
	switch {
	case strings.HasPrefix(digits, "+"):
		digits = digits[1:]
	case strings.HasPrefix(digits, "-"):
		negative = true
		digits = digits[1:]
	}
	if digits == "" {
		return 0, errBlockSizeNotDecimal
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, errBlockSizeNotDecimal
		}
	}
	parsed, err := strconv.ParseUint(digits, 10, 32)
	if err != nil {
		return 0, command.OptionError(invalidBlockSizeMessage())
	}
	if parsed == 0 {
		return 0, nil
	}
	if negative || !catalog.ValidChunkSize(uint32(parsed)) {
		return 0, command.OptionError(invalidBlockSizeMessage())
	}
	return uint32(parsed), nil
}

func invalidBlockSizeMessage() string {
	return fmt.Sprintf(
		"--block-size must be 0 for the default or a power of two from %d to %d bytes",
		catalog.MinChunkSize, catalog.MaxChunkSize,
	)
}

func shareFrontend(flags *command.FlagSet, override, saved string) (string, error) {
	// Presence matters: an explicitly empty override cannot silently restore a
	// saved frontend the caller intended to replace.
	explicit := flags.WasSet("front-url")
	if !explicit {
		override = saved
	}
	if override != "" || explicit {
		if err := relayconfig.ValidateFrontURL(override); err != nil {
			return "", err
		}
	}
	return override, nil
}

// Configuration loaders and validators own safe repair diagnostics; arbitrary
// storage errors stay opaque so document contents and credentials never leak.
func savedConfigurationFailure(err error) string {
	message := relayconfig.FormatLoadError(err)
	if errors.Is(err, relayconfig.ErrRepeatedMember) {
		return message + "; alternatively, wind config import <file> replaces all saved settings"
	}
	return message
}
