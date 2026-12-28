package peerset

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func (p *Path) maintainResources(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	native := p.config.Native
	if native == nil || ctx.Err() != nil {
		return
	}
	changes, err := p.syncResourceDemand()
	if err != nil {
		return
	}
	defer native.RetainMaintenance()()
	// Track the last published resourceVersion so startup or periodic sends
	// that already observed a concurrent demand transition never re-emit a
	// redundant PeerPathDemand on a stale wakeup, while transitions arriving
	// during SetDemand or SendPeerPathControl are never lost.
	var sentVersion uint64
	nextRefresh := time.Time{}
	for {
		if ctx.Err() != nil {
			return
		}
		now := p.owner.config.Clock.Now()
		refreshDue := nextRefresh.IsZero() || !now.Before(nextRefresh)
		if refreshDue || p.currentResourceVersion() != sentVersion {
			p.drainResourceChange()
			_, version, mapping, err := p.syncResourceDemandState()
			sentVersion = version
			if err == nil {
				p.sendControlWithDemand(ctx, protocolsession.PeerPathDemand, mapping)
				nextRefresh = now.Add(nativepeer.ControlRefresh)
			} else if refreshDue {
				nextRefresh = now.Add(nativepeer.ControlRefresh)
			}
			continue
		}
		delay := max(nextRefresh.Sub(now), time.Nanosecond)
		timer := p.owner.config.Clock.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.resourceChanges:
			timer.Stop()
		case change := <-changes:
			timer.Stop()
			p.handleNativeChange(ctx, change)
		case <-timer.C():
		}
	}
}
func (p *Path) sendControl(ctx context.Context, kind protocolsession.PeerPathControlKind) {
	p.sendControlWithDemand(ctx, kind, p.mappingDemand())
}
func (p *Path) sendControlWithDemand(ctx context.Context, kind protocolsession.PeerPathControlKind, mapping bool) {
	if p.config.Controls == nil || p.config.Native == nil {
		return
	}
	body, err := p.config.Native.Control([16]byte(p.key.session), p.key.path, kind, mapping)
	if err == nil {
		_ = p.config.Controls.SendPeerPathControl(ctx, body)
	}
}
func (p *Path) advanceNetworkGeneration(generation uint64) {
	p.mu.Lock()
	if !p.retired && generation > p.networkGeneration {
		p.networkGeneration = generation
	}
	p.mu.Unlock()
}

func (p *Path) observeLeaseGeneration() uint64 {
	if p.config.Native == nil {
		return 0
	}
	// Native.Generation reports the currently installed lease generation, which
	// lags behind Native.NetworkGeneration after a local network switch until
	// the next attempt activates a new lease; keep networkGeneration monotonic.
	generation := p.config.Native.Generation([16]byte(p.key.session), p.key.path)
	if generation > 0 {
		p.advanceNetworkGeneration(generation)
	}
	return generation
}

func (p *Path) syncResourceDemand() (<-chan nativepeer.Change, error) {
	changes, _, _, err := p.syncResourceDemandState()
	return changes, err
}

func (p *Path) syncResourceDemandState() (<-chan nativepeer.Change, uint64, bool, error) {
	if p.config.Native == nil {
		return nil, 0, false, nil
	}
	p.nativeMu.Lock()
	defer p.nativeMu.Unlock()
	mapping, version := p.resourceDemandState()
	changes, err := p.config.Native.SetDemand([16]byte(p.key.session), p.key.path, mapping)
	return changes, version, mapping, err
}

var errNetworkGenerationReplaced = errors.New("network generation replaced")

func (p *Path) hasConnectivityHint() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hints.any()
}

func (p *Path) hasMappingHint() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hints.mappingReady()
}

func (p *Path) snapshotHints() hintSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hints.snapshot()
}

func (p *Path) settleFailedAttemptHints(preHints hintSnapshot, attemptGen uint64) {
	p.mu.Lock()
	// Never settle hints if a newer local network generation superseded this
	// attempt; that newer generation has not had its own attempt yet.
	if attemptGen >= p.replacedGeneration {
		p.hints.settleUpTo(preHints)
	}
	p.mu.Unlock()
}

func (p *Path) recordReplacementLocked(generation uint64) {
	p.hints.recordLocalNetwork(generation)
	p.replacedGeneration = generation
}

// recordStartedReplacementLocked advances replacedGeneration when Start
// installs a newer local lease before LocalNetworkChanged arrives, without
// synthesizing an unsettled localNetwork hint for an attempt already on it.
func (p *Path) recordStartedReplacementLocked(startGeneration, activeGen uint64) {
	if startGeneration != 0 && activeGen > startGeneration && activeGen > p.replacedGeneration && !p.retired {
		p.replacedGeneration = activeGen
	}
}

func (p *Path) mappingDemandLocked() bool {
	return p.demand == ContentDemand && p.resourceActive
}

func (p *Path) mappingDemand() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mappingDemandLocked()
}

func (p *Path) resourceDemandState() (bool, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mappingDemandLocked(), p.resourceVersion
}

func (p *Path) currentResourceVersion() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resourceVersion
}

func (p *Path) setResourceActive(active bool) {
	p.mu.Lock()
	before := p.mappingDemandLocked()
	p.resourceActive = active
	changed := before != p.mappingDemandLocked()
	if changed {
		p.resourceVersion++
	}
	p.mu.Unlock()
	if !changed {
		return
	}
	_, _ = p.syncResourceDemand()
	p.signalResourceChange()
}

func (p *Path) refreshResourceDemand() {
	p.mu.Lock()
	p.resourceVersion++
	p.mu.Unlock()
	p.signalResourceChange()
}

// PeerPathControl is session-scoped; bind the demuxing handler once per session
// rather than per Path so concurrent direct paths never overwrite the session
// slot or pin retired Path instances in the callback closure.
func (s *PeerSet) bindPeerPathControls(session protocolsession.ProtocolSessionID, controls PeerPathControlSession) {
	if controls == nil {
		return
	}
	controls.SetPeerPathControlHandler(func(_ context.Context, body []byte) error {
		s.applyPeerPathControl(session, body)
		return nil
	})
}

func (s *PeerSet) applyPeerPathControl(session protocolsession.ProtocolSessionID, body []byte) {
	control, err := protocolsession.DecodePeerPathControl(body)
	if err != nil {
		return
	}
	s.mu.Lock()
	path := s.paths[pathKey{session, v2signal.PeerPathID(control.PeerPathID)}]
	s.mu.Unlock()
	if path != nil && path.config.Native != nil {
		path.config.Native.ApplyControl([16]byte(path.key.session), body)
	}
}
func (p *Path) handleNativeChange(ctx context.Context, change nativepeer.Change) {
	p.mu.Lock()
	if change.Retired {
		p.retired = true
	}
	if p.retired {
		// Retirement is absorbing (matching nativepeer.mergeChange): once a path
		// is retired, ignore subsequent hints, generation updates, and outgoing
		// mapping notices while still waking the path loop to terminate.
		p.mu.Unlock()
		p.signalWake()
		return
	}
	if change.ReplacesNetwork() && change.NetworkGenerationID > p.networkGeneration {
		p.recordReplacementLocked(change.NetworkGenerationID)
	}
	if change.RetrySource.IsValid() && change.NetworkGenerationID >= p.networkGeneration {
		p.hints.networkOpportunity.mark()
	}
	if change.NetworkGenerationID > p.networkGeneration {
		p.networkGeneration = change.NetworkGenerationID
	}
	localMappingCurrent := change.LocalMappingReady &&
		(change.NetworkGenerationID == 0 || change.NetworkGenerationID >= p.networkGeneration)
	if localMappingCurrent {
		p.hints.recordLocalMapping()
	}
	if change.RemoteNetworkChanged {
		p.hints.recordRemoteNetwork()
	}
	if change.RemoteMappingReady {
		p.hints.recordRemoteMapping()
	}
	p.mu.Unlock()
	if localMappingCurrent {
		p.sendControl(ctx, protocolsession.PeerPathMappingReady)
	}
	p.signalWake()
}
