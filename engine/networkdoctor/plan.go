package networkdoctor

import (
	"context"
	"strconv"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

const directoryTimeout = 3 * time.Second

type probePlan struct {
	pool            icepolicy.ICEEndpointPool
	relays          []relayplan.Candidate
	directoryFailed bool
}

// Use only enabled saved endpoints and trusted release data. Starting the live
// runtime would also enroll accounts, sample community nodes and update health.
func (d Doctor) plan(ctx context.Context) (probePlan, error) {
	if d.Settings == nil {
		return probePlan{}, relayconfig.ErrConfig
	}
	settings, err := d.Settings()
	if err != nil {
		return probePlan{}, err
	}
	intent, err := relayconfig.ShareIntent(settings, nil)
	if err != nil {
		return probePlan{}, err
	}
	only := intent.Mode() != relayprofile.Planned
	candidates := intent.Candidates()
	configured := make([]string, len(candidates))
	for i, c := range candidates {
		configured[i] = c.PublicURL
	}
	directory, err := d.directory(ctx, only)
	if err != nil {
		return probePlan{}, err
	}
	now := time.Now()
	plan, err := relayplan.Build(relayplan.Input{
		Directory: directory.payload, Configured: configured, Now: now,
		SelectionSeed: strconv.FormatInt(now.UnixNano(), 10),
		Policy:        relayplan.Policy{ConfiguredOnly: only, GlobalPairCoversMainland: directory.globalPair},
	})
	if err != nil {
		return probePlan{}, err
	}
	return probePlan{pool: icepolicy.DirectoryPool(directory.payload), relays: append(plan.Configured, plan.Network...), directoryFailed: directory.unavailable}, nil
}

type directorySelection struct {
	payload     nodedirectory.Payload
	globalPair  bool
	unavailable bool
}

func (d Doctor) directory(ctx context.Context, configuredOnly bool) (directorySelection, error) {
	if configuredOnly || d.Network == nil {
		return directorySelection{}, nil
	}
	network, err := d.Network()
	if err != nil || network == nil || len(network.Directory.Roots) == 0 {
		return directorySelection{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, directoryTimeout)
	defer cancel()
	snapshot, err := networkdirectory.ProbeSnapshot(ctx, network.Directory)
	if err != nil {
		return directorySelection{unavailable: true}, nil
	}
	return directorySelection{payload: snapshot.Payload(), globalPair: network.GlobalPairCoversMainland}, nil
}
