package networkdoctor

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
)

type probePlan struct {
	scope       RelayScope
	pool        icepolicy.ICEEndpointPool
	stunBlocked Reason
	relays      []relayTarget
	checks      []Check
}

type relayTarget struct {
	address       string
	source        Source
	profileNumber int
}

// A diagnostic can inspect sockets even when settings cannot be trusted.
// Never reinterpret an unreadable selection as permission to use public hosts.
func (d Doctor) plan(ctx context.Context) probePlan {
	if d.Settings == nil {
		return unavailableSettings(SettingsUnavailable)
	}
	settings, err := d.Settings()
	if err != nil {
		if errors.Is(err, relayconfig.ErrConfig) {
			return unavailableSettings(SettingsInvalid)
		}
		return unavailableSettings(SettingsUnavailable)
	}
	if settings.Validate() != nil {
		return unavailableSettings(SettingsInvalid)
	}

	// Selected mode restricts relay registration. The same local signed STUN
	// catalog is still useful without authorizing a mirror refresh.
	policy := networkdirectory.RefreshIfNeeded
	if settings.ConfiguredOnly {
		policy = networkdirectory.LocalOnly
	}
	directory, globalPair, check := d.directory(ctx, policy)
	p := probePlan{scope: SavedAndInitialOfficial}
	if settings.ConfiguredOnly {
		p.scope = EnabledSavedOnly
	}
	if check.Kind != "" {
		p.checks = append(p.checks, check)
	}
	if check.Status == InspectionError {
		p.stunBlocked = check.Reason
	} else {
		p.pool = icepolicy.DirectoryPool(directory)
	}

	// ShareIntent additionally requires at least one selected relay to publish a
	// link. An empty selection is itself a useful result here.
	now := time.Now()
	plan, err := relayplan.Build(relayplan.Input{
		Directory: directory, Configured: settings.ActiveRelays, Now: now,
		SelectionSeed: strconv.FormatInt(now.UnixNano(), 10),
		Policy:        relayplan.Policy{ConfiguredOnly: settings.ConfiguredOnly, GlobalPairCoversMainland: globalPair},
	})
	if err != nil {
		p.checks = append(p.checks, inspectionError(Relay, SettingsInvalid))
		return p
	}
	for _, c := range plan.Configured {
		p.relays = append(p.relays, relayTarget{address: c.URL, source: SavedRelay, profileNumber: settings.ProfileNumber(c.URL)})
	}
	for _, c := range plan.Network {
		p.relays = append(p.relays, relayTarget{address: c.URL, source: OfficialRelay})
	}
	if len(p.relays) == 0 {
		reason := NoRelayProbeTarget
		switch {
		case settings.ConfiguredOnly:
			reason = NoEnabledRelay
		case check.Reason != "":
			reason = check.Reason
		}
		p.checks = append(p.checks, skipped(Relay, reason))
	}
	return p
}

func unavailableSettings(reason Reason) probePlan {
	return probePlan{stunBlocked: reason, checks: []Check{inspectionError(Settings, reason), skipped(Relay, reason)}}
}

func (d Doctor) directory(ctx context.Context, policy networkdirectory.ProbePolicy) (nodedirectory.Payload, bool, Check) {
	if d.Network == nil {
		return nodedirectory.Payload{}, false, Check{}
	}
	network, err := d.Network()
	if err != nil {
		return nodedirectory.Payload{}, false, inspectionError(Directory, NetworkInvalid)
	}
	if network == nil || len(network.Directory.Roots) == 0 {
		return nodedirectory.Payload{}, false, Check{}
	}
	snapshot, err := networkdirectory.ProbeSnapshot(ctx, network.Directory, policy)
	if ctx.Err() != nil {
		return nodedirectory.Payload{}, false, skipped(Directory, failure(ctx.Err()))
	}
	if err != nil {
		return nodedirectory.Payload{}, false, directoryFailure(err)
	}
	return snapshot.Payload(), network.GlobalPairCoversMainland, Check{Kind: Directory, Status: Passed}
}

func directoryFailure(err error) Check {
	check := Check{Kind: Directory, Status: Failed, Reason: DirectoryUnavailable}
	if problem, ok := errors.AsType[*networkdirectory.UnavailableError](err); ok {
		switch problem.Reason {
		case networkdirectory.TrustStateUnreadable:
			return inspectionError(Directory, TrustStateUnreadable)
		case networkdirectory.TrustStateInvalid:
			return inspectionError(Directory, TrustStateInvalid)
		case networkdirectory.InvalidConfiguration:
			return inspectionError(Directory, NetworkInvalid)
		case networkdirectory.RefreshFailed:
			check.Reason = DirectoryRefreshFailed
			if errors.Is(err, nodedirectory.ErrRollback) || errors.Is(err, nodedirectory.ErrSignature) ||
				errors.Is(err, nodedirectory.ErrFormat) || errors.Is(err, nodedirectory.ErrAliasReassigned) {
				check.Reason = DirectoryRejected
			} else if proxy := proxyroute.SharedFailure(problem.MirrorFailures()); proxy != nil {
				// Mirrors can agree on the problem without returning the same HTTP status.
				check.Reason = Reason(proxy.Problem)
			}
		}
	} else if errors.Is(err, nodedirectory.ErrExpired) {
		check.Reason = DirectoryExpired
	} else {
		return inspectionError(Directory, TrustStateInvalid)
	}
	return check
}
