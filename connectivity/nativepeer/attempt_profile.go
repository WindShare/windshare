package nativepeer

import (
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/v2signal"
)

// The two original profiles bound exploration across generation changes.
// Filtering one for a partial bind must not erase its spent endpoint IDs.
type profileWave struct {
	started         time.Time
	primary, backup icepolicy.AttemptICEProfile
}

func (w *profileWave) selectProfile(pool icepolicy.ICEEndpointPool, selection icepolicy.SelectionRequest, facts icepolicy.GenerationFacts) icepolicy.AttemptICEProfile {
	if !selection.IPv4 && !selection.IPv6 {
		return icepolicy.SelectAttemptProfile(icepolicy.ICEEndpointPool{}, selection, facts)
	}
	if w.primary.EndpointCount() == 0 {
		w.primary = icepolicy.SelectAttemptProfile(pool, selection, facts)
		return w.primary
	}
	if w.backup.EndpointCount() == 0 {
		selection.UsedEndpointIDs = w.primary.EndpointIDs()
		selection.UsedFailureDomains = w.primary.FailureDomains()
		w.backup = icepolicy.SelectAttemptProfile(pool, selection, facts)
		if w.backup.EndpointCount() > 0 {
			return w.backup
		}
	} else if backup := icepolicy.RebindAttemptProfile(w.backup, selection, facts); backup.EndpointCount() > 0 {
		return backup
	}
	return icepolicy.RebindAttemptProfile(w.primary, selection, facts)
}

func (n *NativePeerConnectivity) selectProfileLocked(path *pathResources, pool icepolicy.ICEEndpointPool, sequence uint64) icepolicy.AttemptICEProfile {
	now := n.config.Now()
	if path.wave.started.IsZero() || now.Sub(path.wave.started) >= WaveLifetime {
		path.wave = profileWave{started: now}
	}
	selection := icepolicy.NewSelectionRequest(path.generation, path.wave.started, sequence, now, path.lease.PrimaryAddresses())
	return path.wave.selectProfile(pool, selection, path.facts.Snapshot())
}
func (p *PreparedAttempt) attemptObserver() func(pionpeer.Event) {
	n, key, profile, binding, generation := p.native, p.key, p.profile, p.request.Binding, p.generation
	subject := Subject{ProtocolSessionID: key.session, PeerPathID: [16]byte(key.path), AttemptID: [16]byte(binding.AttemptID), AttemptSequence: binding.AttemptSequence, NetworkGenerationID: generation, ICEProfileID: profile.ID(), Side: n.config.Side}
	facts := p.facts
	var profileResult sync.Once
	return func(event pionpeer.Event) {
		switch event.Milestone {
		case pionpeer.HostSTUNDiscovered, pionpeer.GatheringComplete:
			// A probe can confirm an already-advertised mapping. Only discovery, or
			// gathering that finished without it, settles the profile's outcome.
			if profile.EndpointCount() > 0 {
				profileResult.Do(func() {
					facts.RecordProfile(profile, event.Milestone == pionpeer.HostSTUNDiscovered, event.At)
				})
			}
		}
		p.recordSelectedPair(event.Pair)
		n.observeProvider(subject, event)
	}
}

func (n *NativePeerConnectivity) BeginWave(session [16]byte, pathID v2signal.PeerPathID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	path, err := n.pathLocked(pathKey{session, pathID})
	if err != nil {
		return
	}
	path.wave = profileWave{started: n.config.Now()}
}
