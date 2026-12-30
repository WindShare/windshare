package account

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

type nodeState struct {
	key         [32]byte
	expires     time.Time
	publicRelay serviceauthority.PublicRelay
	available   bool
}

type initialProbe uint8

const (
	probePending initialProbe = iota
	probeAwaited
	probeComplete
)

type nodePoller struct {
	initial initialProbe
	refs    int
	cancel  context.CancelFunc
}

// nodePolicyCache owns relay node descriptor discovery and anonymous-admission
// caching independently of account credential state. Active polling follows
// pending-attribution demand, while verified signed policies remain reusable
// until signature expiry or directory key rotation.
// Lock ordering with Service: Service.mu -> nodePolicyCache.mu.
type nodePolicyCache struct {
	ctx                    context.Context
	workers                *sync.WaitGroup
	client                 HTTPClient
	now                    func() time.Time
	resolveNode            func(string) (Node, bool)
	onChange               func()
	diagnostics            diagnostics.Sink
	mu                     sync.Mutex
	policies               map[string]nodeState
	pollers                map[string]*nodePoller
	inFlight               map[string]chan struct{}
	anonymousInvalidations map[string]uint64
}

func newNodePolicyCache(
	ctx context.Context,
	workers *sync.WaitGroup,
	client HTTPClient,
	now func() time.Time,
	resolveNode func(string) (Node, bool),
	onChange func(),
	sink diagnostics.Sink,
) *nodePolicyCache {
	return &nodePolicyCache{
		ctx:                    ctx,
		workers:                workers,
		client:                 client,
		now:                    now,
		resolveNode:            resolveNode,
		onChange:               onChange,
		diagnostics:            sink,
		policies:               make(map[string]nodeState),
		pollers:                make(map[string]*nodePoller),
		inFlight:               make(map[string]chan struct{}),
		anonymousInvalidations: make(map[string]uint64),
	}
}

func (cache *nodePolicyCache) retain(address string) {
	if cache.ctx.Err() != nil {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if poller := cache.pollers[address]; poller != nil {
		poller.refs++
		return
	}
	nodeCtx, cancel := context.WithCancel(cache.ctx)
	poller := &nodePoller{initial: probePending, refs: 1, cancel: cancel}
	cache.pollers[address] = poller
	cache.workers.Go(func() {
		cache.pollNode(nodeCtx, address, poller)
	})
}

func (cache *nodePolicyCache) release(address string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	poller := cache.pollers[address]
	if poller == nil {
		return
	}
	if poller.refs > 0 {
		poller.refs--
	}
	if poller.refs > 0 {
		return
	}
	poller.cancel()
	delete(cache.pollers, address)
	cache.pruneExpiredPoliciesLocked(cache.now())
}

type nodeAnonymousPolicy uint8

const (
	nodeAnonymousUnknown nodeAnonymousPolicy = iota
	nodeAnonymousDiscovering
	nodeAnonymousPermitted
	nodeAnonymousDisallowed
)

func (state nodeState) permits(key [32]byte, now time.Time) bool {
	return state.key == key && state.expires.After(now) && state.available && state.publicRelay == serviceauthority.RelayAnonymous
}

func (state nodeState) disallowsAnonymous(key [32]byte, now time.Time) bool {
	return state.key == key && state.expires.After(now) && state.available && state.publicRelay == serviceauthority.RelayAuthenticated
}

func (state nodeState) cacheable(now time.Time) bool {
	return state.expires.After(now) && state.available &&
		(state.publicRelay == serviceauthority.RelayAnonymous || state.publicRelay == serviceauthority.RelayAuthenticated)
}

func (cache *nodePolicyCache) policy(address string, node Node) nodeAnonymousPolicy {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.policyLocked(address, node)
}

// Recheck the cache and subscribe under the same lock. An anonymous answer
// can arrive between starting discovery and deciding to end CLI startup.
func (cache *nodePolicyCache) initialPolicy(address string, node Node) nodeAnonymousPolicy {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	policy := cache.policyLocked(address, node)
	if poller := cache.pollers[address]; policy == nodeAnonymousUnknown && poller != nil && poller.initial != probeComplete {
		poller.initial = probeAwaited
		return nodeAnonymousDiscovering
	}
	return policy
}

func (cache *nodePolicyCache) policyLocked(address string, node Node) nodeAnonymousPolicy {
	state, ok := cache.policies[address]
	if !ok {
		return nodeAnonymousUnknown
	}
	now := cache.now()
	if state.permits(node.Key, now) {
		return nodeAnonymousPermitted
	}
	if state.disallowsAnonymous(node.Key, now) {
		return nodeAnonymousDisallowed
	}
	// Evict expired, key-mismatched, or transient/non-policy entries on read so
	// callers rediscover against the node's current directory key and state.
	delete(cache.policies, address)
	return nodeAnonymousUnknown
}

// invalidateAnonymous evicts a stale positive anonymous policy after a live
// relay rejects anonymous admission, so subsequent shares rediscover instead
// of repeating failed anonymous dials until descriptor expiry. Bumping the
// per-address invalidation epoch also prevents an in-flight pre-rejection
// discovery from writing a stale anonymous descriptor back into the cache.
func (cache *nodePolicyCache) invalidateAnonymous(address string) {
	cache.mu.Lock()
	cache.anonymousInvalidations[address]++
	if state, ok := cache.policies[address]; ok && state.publicRelay == serviceauthority.RelayAnonymous {
		delete(cache.policies, address)
	}
	cache.mu.Unlock()
}

func (cache *nodePolicyCache) pruneExpiredPoliciesLocked(now time.Time) {
	for address, policy := range cache.policies {
		if !policy.expires.After(now) {
			delete(cache.policies, address)
		}
	}
}

func (cache *nodePolicyCache) put(address string, state *nodeState) {
	cache.mu.Lock()
	if state == nil {
		delete(cache.policies, address)
	} else {
		cache.policies[address] = *state
	}
	cache.mu.Unlock()
}

func (cache *nodePolicyCache) pollerCount() int {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return len(cache.pollers)
}

func (cache *nodePolicyCache) policyCount() int {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return len(cache.policies)
}

func (cache *nodePolicyCache) pollNode(ctx context.Context, address string, poller *nodePoller) {
	// Respect an already-cached verified account-only policy on initial entry so
	// concurrent shares do not immediately re-probe /.well-known/windshare while
	// another anonymous-capable relay is finishing its handshake, while still
	// refreshing periodically if the share remains waiting.
	wait := cache.initialPollWait(address)
	if wait == 0 {
		cache.refreshNode(ctx, address, poller)
		wait = RefreshInterval
	}
	// Even a failed first probe settles startup. Later probes are for live
	// policy changes and must not extend the foreground command's wait.
	cache.mu.Lock()
	wake := poller.initial == probeAwaited && cache.pollers[address] == poller
	poller.initial = probeComplete
	cache.mu.Unlock()
	if wake && cache.onChange != nil {
		cache.onChange()
	}
	for waitForNodePoll(ctx, wait) {
		cache.refreshNode(ctx, address, poller)
		wait = RefreshInterval
	}
}

func (cache *nodePolicyCache) initialPollWait(address string) time.Duration {
	node, official := cache.resolveNode(address)
	if !official {
		return 0
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	state, ok := cache.policies[address]
	if !ok {
		return 0
	}
	now := cache.now()
	if !state.disallowsAnonymous(node.Key, now) {
		return 0
	}
	return min(RefreshInterval, state.expires.Sub(now))
}

func waitForNodePoll(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (cache *nodePolicyCache) refreshNode(ctx context.Context, address string, poller *nodePoller) {
	node, official := cache.resolveNode(address)
	if !official {
		cache.mu.Lock()
		if cache.pollers[address] == poller && ctx.Err() == nil {
			delete(cache.policies, address)
		}
		cache.mu.Unlock()
		return
	}
	done, invalidationEpoch, acquired := cache.beginDiscover(ctx, address, poller, node)
	if !acquired {
		return
	}
	defer cache.endDiscover(address, done)
	// Let an already-started discovery finish warming the signed policy cache
	// even if attribution commits mid-flight; Service.Close still cancels it via
	// cache.ctx, while beginDiscover prevents overlapping fetches for the same node.
	descriptor, err := cache.discover(cache.ctx, address, node.Key)
	if err != nil {
		return
	}
	changed := false
	permits := false
	cache.mu.Lock()
	if cache.ctx.Err() == nil {
		now := cache.now()
		before := cache.policies[address].permits(node.Key, now)
		next := nodeState{
			key:         node.Key,
			expires:     time.Unix(int64(descriptor.ExpiresAt), 0),
			publicRelay: descriptor.PublicRelay,
			available:   descriptor.Services.Relay,
		}
		staleAnonymous := next.publicRelay == serviceauthority.RelayAnonymous &&
			cache.anonymousInvalidations[address] != invalidationEpoch
		if !staleAnonymous {
			permits = next.permits(node.Key, now)
			if next.cacheable(now) {
				// Retain verified signed anonymous and account-only policies until expiry
				// or key rotation. Transient states (budget_exhausted, unavailable,
				// disabled) are evicted so already-anonymous shares keep them retryable
				// instead of misclassifying them as account-only.
				cache.policies[address] = next
			} else {
				delete(cache.policies, address)
			}
			changed = cache.pollers[address] != nil && before != permits
		}
	}
	cache.mu.Unlock()
	// Notify after releasing cache.mu to preserve Service.mu -> nodePolicyCache.mu order.
	// Skip broadcasts when the effective anonymous-admission outcome is unchanged
	// so steady-state descriptor renewals do not spuriously wake observers.
	if changed {
		if cache.diagnostics.Enabled() {
			fields := networkendpoint.RelayDiagnosticFields(address)
			fields["permits_anonymous"] = diagnostics.Bool(permits)
			cache.diagnostics.Emit(diagnostics.New("account_node_policy_changed", fields).At(cache.now()))
		}
		if cache.onChange != nil {
			cache.onChange()
		}
	}
}

func (cache *nodePolicyCache) beginDiscover(ctx context.Context, address string, poller *nodePoller, node Node) (chan struct{}, uint64, bool) {
	for {
		cache.mu.Lock()
		if cache.pollers[address] != poller || ctx.Err() != nil {
			cache.mu.Unlock()
			return nil, 0, false
		}
		wait := cache.inFlight[address]
		if wait == nil {
			done := make(chan struct{})
			epoch := cache.anonymousInvalidations[address]
			cache.inFlight[address] = done
			cache.mu.Unlock()
			return done, epoch, true
		}
		cache.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, 0, false
		case <-wait:
		}
		if cache.policy(address, node) != nodeAnonymousUnknown {
			return nil, 0, false
		}
	}
}

func (cache *nodePolicyCache) endDiscover(address string, done chan struct{}) {
	cache.mu.Lock()
	if cache.inFlight[address] == done {
		delete(cache.inFlight, address)
	}
	close(done)
	cache.mu.Unlock()
}

func (cache *nodePolicyCache) discover(ctx context.Context, address string, key [32]byte) (serviceauthority.Descriptor, error) {
	endpoint, err := v2.NormalizeRelayEndpoint(address)
	if err != nil {
		return serviceauthority.Descriptor{}, err
	}
	uri, err := url.Parse(endpoint.DialURL)
	if err != nil {
		return serviceauthority.Descriptor{}, err
	}
	switch uri.Scheme {
	case "wss":
		uri.Scheme = "https"
	case "ws":
		uri.Scheme = "http"
	}
	uri.Path, uri.RawPath, uri.RawQuery, uri.Fragment = "/.well-known/windshare", "", "", ""
	requestContext, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, uri.String(), nil)
	if err != nil {
		return serviceauthority.Descriptor{}, err
	}
	response, err := cache.client.Do(request)
	if err != nil {
		return serviceauthority.Descriptor{}, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, serviceauthority.MaximumDescriptorBytes+1))
	if err != nil || response.StatusCode != http.StatusOK {
		return serviceauthority.Descriptor{}, errors.Join(serviceauthority.ErrFormat, err)
	}
	descriptor, err := serviceauthority.VerifyDescriptor(data, key, cache.now())
	if err != nil {
		return descriptor, err
	}
	if descriptor.RelayEndpoint != endpoint.IdentityURL {
		return serviceauthority.Descriptor{}, serviceauthority.ErrSignature
	}
	return descriptor, nil
}
