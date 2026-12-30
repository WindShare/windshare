// Package networkruntime assembles directory trust, recent connection facts and
// frontend health without giving library callers implicit infrastructure.
package networkruntime

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

type Runtime struct {
	community         *community.Pool
	communityKick     chan struct{}
	ownerKick         chan struct{}
	communityOrigin   string // Explicit per-share origin override; empty follows settings or built-in frontend.
	workers           sync.WaitGroup
	activityChanged   chan struct{}
	activity          Activity
	lastRelayRefresh  time.Time
	relayGeneration   uint64
	accounts          *account.Service
	config            networkconfig.Config
	directory         *networkdirectory.Directory
	directoryError    error
	diagnostics       diagnostics.Sink
	now               func() time.Time
	httpTransport     http.RoundTripper
	watcher           *networkstate.Watcher
	ownWatcher        bool
	health            nodeHealth
	selectionSeed     string
	shareSequence     atomic.Uint64
	mu                sync.Mutex
	eligibilityKnown  bool
	eligibilityPaused bool
	communityStateErr string
	backupGeneration  uint64
	ctx               context.Context
	cancel            context.CancelFunc
}

func New(config *networkconfig.Config, now func() time.Time, selectionSeed string, sink diagnostics.Sink, watcher *networkstate.Watcher) (*Runtime, error) {
	ctx, cancel := context.WithCancel(context.Background())
	ownWatcher := watcher == nil
	if watcher == nil {
		watcher = networkstate.NewWatcher(networkstate.WatcherConfig{Now: now})
	}
	r := &Runtime{diagnostics: sink, now: now, selectionSeed: selectionSeed, watcher: watcher, ownWatcher: ownWatcher, ctx: ctx, cancel: cancel}
	if config == nil {
		return r, nil
	}
	r.config = *config
	cleanup := func() {
		cancel()
		if r.directory != nil {
			r.directory.Close()
		}
		if ownWatcher {
			watcher.Close()
		}
	}
	for _, frontend := range []string{config.LinkHost, config.BackupEntry} {
		if frontend != "" {
			if err := relayconfig.ValidateFrontURL(frontend); err != nil {
				cleanup()
				return nil, err
			}
		}
	}
	directoryConfig := config.Directory
	directoryConfig.Now = now
	directoryConfig.Diagnostics = sink
	var err error
	r.directory, err = networkdirectory.New(directoryConfig)
	if err != nil {
		// Corrupt or inaccessible trust state must fail closed for directory use,
		// without taking the user's independently configured relays down with it.
		r.directoryError = err
		r.emitDirectoryInitFailure(directoryConfig.Network, err)
	}
	if config.Authority != nil {
		authority := *config.Authority
		authority.Now, authority.ResolveNode, authority.Diagnostics = now, r.officialNode, sink
		r.accounts, err = account.New(authority)
		if err != nil {
			cleanup()
			return nil, err
		}
	}
	r.startMaintenance()
	return r, nil
}

func (r *Runtime) Close() {
	r.cancel()
	r.workers.Wait()
	if r.community != nil {
		r.community.Close()
	}
	r.accounts.Close()
	if r.directory != nil {
		r.directory.Close()
	}
	if r.ownWatcher {
		r.watcher.Close()
	}
}

type Selection struct {
	Relays            []relayprofile.Registration
	Standby           []relayprofile.Registration
	Discovery         *community.Startup
	authorization     *account.ShareAuthorization
	Plan              relayplan.Plan
	Frontend          string
	AlternateFrontend string
	useAliases        bool
	Decision          networkconfig.Decision
}

func (selection Selection) Attribution() (serviceauthority.ShareAttribution, <-chan struct{}) {
	return selection.authorization.Attribution()
}

func (selection Selection) ReleaseAuthorization() { selection.authorization.Close() }

func (r *Runtime) Plan(ctx context.Context, intent relayprofile.Intent, frontend string) (Selection, error) {
	if err := intent.Validate(); err != nil {
		return Selection{}, err
	}
	configured := intent.Candidates()
	var urls []string
	for _, candidate := range configured {
		urls = append(urls, candidate.PublicURL)
	}
	only := intent.Mode() != relayprofile.Planned
	front := r.frontend(frontend)
	if front.primary != "" {
		// Validate before deriving community scope or bootstrapping so malformed
		// explicit overrides cannot latch r.communityOrigin or wake background probes.
		if err := relayconfig.ValidateFrontURL(front.primary); err != nil {
			return Selection{}, err
		}
	}
	scope := community.Scope{Origin: frontendOrigin(front.primary)}
	var allowed bool
	var settings relayconfig.Config
	if !only && intent.CommunityAllowed() && scope.Origin != "" {
		settings, allowed = r.communitySettings(ctx)
		if err := ctx.Err(); err != nil {
			return Selection{}, err
		}
	}
	// Bootstrap can rebuild the same share several times. Allocate its
	// sequence once, independently of the clock and readiness checks.
	input := relayplan.Input{Configured: urls, Policy: relayplan.Policy{ConfiguredOnly: only}}
	if !only {
		input.ShareSequence = r.shareSequence.Add(1)
	}
	var facts relayplan.Input
	var round *community.RelayRound
	build := func() (relayplan.Plan, error) {
		// Bootstrap may cross a network change. Rank candidates against one
		// observation, but let registration use the egress at dial time.
		scope.Generation = r.generation()
		// Capture the producers before reading candidates. The final seed can
		// finish between that snapshot and handing the plan to the sender.
		if allowed {
			round = r.community.BeginRelayRound(scope)
		}
		facts = r.planInput(input, scope, allowed, settings.BootstrapNodes)
		return relayplan.Build(facts)
	}
	plan, err := build()
	if allowed {
		r.observeShareOrigin(frontend, settings.FrontURL, scope.Origin)
	}
	if err == nil && !only && len(plan.Configured)+len(plan.Network) == 0 {
		if r.diagnostics.Enabled() {
			r.diagnostics.Emit(diagnostics.New("share_network_bootstrap", diagnostics.Fields{
				"share_sequence":      diagnostics.Uint(input.ShareSequence),
				"network_generation":  diagnostics.Text(plan.Decision.NetworkGeneration),
				"generation":          diagnostics.Uint(plan.Decision.DirectoryGeneration),
				"serial":              diagnostics.Uint(plan.Decision.DirectorySerial),
				"filtered_candidates": diagnostics.Int(int64(len(plan.Decision.Filters))),
				"community_allowed":   diagnostics.Bool(allowed),
			}).At(r.now()))
		}
		plan, err = r.bootstrap(ctx, scope, settings, allowed, build)
	}
	if err != nil {
		return Selection{}, err
	}
	if len(plan.Configured)+len(plan.Network) == 0 {
		return Selection{}, r.noCandidates()
	}
	if plan.Decision.CooldownFallback && r.directory != nil {
		r.directory.TriggerRefresh()
	}
	result := Selection{Plan: plan, Relays: relayprofile.Registrations(configured)}
	result.Discovery = r.startupDiscovery(facts, scope, plan, round)
	result.Decision = networkconfig.Decision{DirectoryGeneration: plan.Decision.DirectoryGeneration, DirectorySerial: plan.Decision.DirectorySerial,
		NetworkGeneration: plan.Decision.NetworkGeneration, ConfiguredOnly: only, CooldownFallback: plan.Decision.CooldownFallback}
	result.Frontend, result.AlternateFrontend, result.Decision.FrontendReason = front.primary, front.alternate, front.reason
	// Only these release frontends are built against this directory's trust roots.
	result.useAliases = result.Frontend != "" && (result.Frontend == r.config.LinkHost || result.Frontend == r.config.BackupEntry)
	for _, candidate := range plan.Configured {
		result.Decision.Candidates = append(result.Decision.Candidates, decisionCandidate(candidate))
	}
	result.authorization = r.shareAuthorization(ctx, plan)
	for _, candidate := range plan.Network {
		result.Relays = append(result.Relays, r.registration(candidate, result, scope.Origin))
		result.Decision.Candidates = append(result.Decision.Candidates, decisionCandidate(candidate))
	}
	for _, candidate := range plan.Standby {
		result.Standby = append(result.Standby, r.registration(candidate, result, scope.Origin))
	}
	for _, filter := range plan.Decision.Filters {
		result.Decision.Filters = append(result.Decision.Filters, networkconfig.Filter{Endpoint: filter.Endpoint, Reason: filter.Reason})
	}
	return result, nil
}

func (r *Runtime) shareAuthorization(ctx context.Context, plan relayplan.Plan) *account.ShareAuthorization {
	switch {
	case len(plan.DirectoryCandidates()) == 0:
		return nil
	case r.accounts == nil:
		return account.NewAnonymousShareAuthorization()
	case len(plan.Configured) > 0 || len(plan.DiscoverySeeds) > 0 || slices.ContainsFunc(plan.NetworkCandidates(), func(c relayplan.Candidate) bool {
		return c.Source == relayplan.Community
	}):
		// Only independent startup work needs to race local account selection.
		// A passive reserve alone does not change the official startup path.
		return r.accounts.PrepareShareAuthorization(ctx)
	default:
		return r.accounts.NewShareAuthorization(ctx)
	}
}

func (r *Runtime) defaultPlan() (relayplan.Plan, error) {
	settings, allowed := r.communitySettings(r.ctx)
	front := r.frontend(settings.FrontURL).primary
	return relayplan.Build(r.planInput(relayplan.Input{}, r.scope(front), allowed, nil))
}

func (r *Runtime) planInput(input relayplan.Input, scope community.Scope, allowed bool, seeds []string) relayplan.Input {
	if !input.Policy.ConfiguredOnly && r.directory != nil {
		if snapshot, usable := r.directory.Snapshot(); usable {
			input.Directory = snapshot.Payload()
		}
	}
	if allowed && !input.Policy.ConfiguredOnly && scope.Origin != "" {
		input.Community = r.community.Candidates(scope)
		// Only a new share may race discovery alongside registration.
		// Status queries must never advertise provisional seed addresses.
		if input.ShareSequence != 0 {
			input.CommunitySeeds = r.community.UnknownSeeds(slices.Concat(seeds, r.config.BootstrapNodes))
		}
	}
	input.Now = r.now()
	input.NetworkGeneration = strconv.FormatUint(scope.Generation, 10)
	input.SelectionSeed = r.selectionSeed
	input.Observations = r.health.Snapshot(scope.Generation, input.Now)
	input.Policy.GlobalPairCoversMainland = r.config.GlobalPairCoversMainland
	return input
}

func (r *Runtime) Accounts() *account.Service { return r.accounts }

func (r *Runtime) officialNode(address string) (account.Node, bool) {
	if r.directory == nil {
		return account.Node{}, false
	}
	snapshot, usable := r.directory.Snapshot()
	if !usable {
		return account.Node{}, false
	}
	endpoint, err := v2.NormalizeRelayEndpoint(address)
	if err != nil {
		return account.Node{}, false
	}
	for _, node := range snapshot.Payload().Nodes {
		other, err := v2.NormalizeRelayEndpoint(node.Relay)
		if err == nil && endpoint.Identity == other.Identity && node.Status != nodedirectory.Draining && node.HasRole("relay") {
			key, err := serviceauthority.PublicKey(node.NodeKey)
			return account.Node{Key: key}, err == nil
		}
	}
	return account.Node{}, false
}

func (r *Runtime) generation() uint64 {
	// The first snapshot describes the same network as a cold-start handshake.
	return max(1, r.watcher.Current().EgressGenerationID())
}

// noRedirectHTTPClient enforces the non-redirect probe policy in one place
// while allowing package tests to substitute a transport without widening
// networkconfig.Config or disabling private LAN access for owned relays.
func (r *Runtime) noRedirectHTTPClient() http.Client {
	transport := r.httpTransport
	if transport == nil {
		transport = proxyroute.DefaultTransport()
	}
	return http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
