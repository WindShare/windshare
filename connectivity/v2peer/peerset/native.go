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
	p.nativeMu.Lock()
	p.mu.Lock()
	admitted := p.lane.ID != 0
	mapping := p.demand == ContentDemand && p.resourceActive
	p.mu.Unlock()
	changes, err := native.SetDemand([16]byte(p.key.session), p.key.path, mapping, admitted)
	p.nativeMu.Unlock()
	if err != nil {
		return
	}
	defer native.RetainMaintenance()()
	nextRefresh := time.Time{}
	for {
		now := p.owner.config.Clock.Now()
		if !now.Before(nextRefresh) {
			p.sendControl(ctx, protocolsession.PeerPathDemand)
			nextRefresh = now.Add(nativepeer.ControlRefresh)
		}
		delay := max(nextRefresh.Sub(now), time.Nanosecond)
		timer := p.owner.config.Clock.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.resourceChanges:
			timer.Stop()
			p.resourceDemand(false)
			p.sendControl(ctx, protocolsession.PeerPathDemand)
		case change := <-changes:
			timer.Stop()
			p.handleNativeChange(ctx, change)
		case <-timer.C():
		}
	}
}
func (p *Path) sendControl(ctx context.Context, kind protocolsession.PeerPathControlKind) {
	if p.config.Controls == nil || p.config.Native == nil {
		return
	}
	body, err := p.config.Native.Control([16]byte(p.key.session), p.key.path, kind, p.mappingDemand())
	if err == nil {
		_ = p.config.Controls.SendPeerPathControl(ctx, body)
	}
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
		p.mu.Lock()
		if generation > p.networkGeneration {
			p.networkGeneration = generation
		}
		p.mu.Unlock()
	}
	return generation
}

func (p *Path) resourceDemand(direct bool) uint64 {
	if p.config.Native == nil {
		return 0
	}
	p.nativeMu.Lock()
	defer p.nativeMu.Unlock()
	p.mu.Lock()
	admitted := direct || p.lane.ID != 0
	mapping := p.demand == ContentDemand && p.resourceActive
	p.mu.Unlock()
	if admitted {
		p.config.Native.SetAdmitted([16]byte(p.key.session), p.key.path, true)
	}
	_, _ = p.config.Native.SetDemand([16]byte(p.key.session), p.key.path, mapping, admitted)
	return p.observeLeaseGeneration()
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

// observeFailedStartReplacement records a local network switch when a failed
// Start still installed a newer lease before LocalNetworkChanged arrived,
// returning the observed lease generation without mutating native demand.
func (p *Path) observeFailedStartReplacement(startGeneration uint64) uint64 {
	leaseGen := p.observeLeaseGeneration()
	if startGeneration == 0 || leaseGen <= startGeneration {
		return leaseGen
	}
	p.mu.Lock()
	if !p.retired && leaseGen > p.replacedGeneration {
		p.recordReplacementLocked(leaseGen)
	}
	p.mu.Unlock()
	return leaseGen
}

func (p *Path) mappingDemand() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.demand == ContentDemand && p.resourceActive
}
func (p *Path) setResourceActive(active bool) {
	p.mu.Lock()
	p.resourceActive = active
	p.mu.Unlock()
	p.resourceDemand(false)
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
	if change.LocalNetworkChanged && change.NetworkGenerationID > p.networkGeneration {
		p.recordReplacementLocked(change.NetworkGenerationID)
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
