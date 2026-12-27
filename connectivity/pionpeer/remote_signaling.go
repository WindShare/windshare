package pionpeer

import (
	"strings"

	"github.com/pion/ice/v4"
	pion "github.com/pion/webrtc/v4"
)

const multicastSuffix = ".local"

type namedHost struct {
	init   pion.ICECandidateInit
	parsed ice.Candidate
}

func multicastHost(init pion.ICECandidateInit) *namedHost {
	if !strings.Contains(init.Candidate, multicastSuffix) {
		return nil
	}
	host, err := ice.UnmarshalCandidate(init.Candidate)
	if err != nil || host.Type() != ice.CandidateTypeHost || !strings.HasSuffix(host.Address(), multicastSuffix) {
		return nil
	}
	// An active TCP peer dials our listener and never needs a dial target.
	if host.TCPType() == ice.TCPTypeActive {
		return nil
	}
	return &namedHost{init, host}
}

func (c *Connection) AddICECandidate(init pion.ICECandidateInit) error {
	if c.remoteHosts == nil {
		return c.PeerConnection.AddICECandidate(init)
	}
	host := multicastHost(init)
	if host == nil {
		return c.PeerConnection.AddICECandidate(init)
	}
	desc := c.RemoteDescription()
	if desc == nil {
		return c.PeerConnection.AddICECandidate(init)
	}
	// Discard stale trickle before sending the name to the LAN.
	// Pion checks the ufrag again when the answer reaches ICE.
	if ufrag, ok := host.parsed.GetExtension("ufrag"); ok && !hasRemoteUfrag(desc.SDP, ufrag.Value) {
		return nil
	}
	c.remoteHosts.enqueue(host)
	return nil
}

func hasRemoteUfrag(sdp, ufrag string) bool {
	attribute := "a=ice-ufrag:" + ufrag
	for line := range strings.SplitSeq(sdp, "\n") {
		if strings.TrimSuffix(line, "\r") == attribute {
			return true
		}
	}
	return false
}

// Inline hosts must follow the same asynchronous path as trickle candidates.
// Wait for Pion to accept the description before starting any LAN queries.
func (c *Connection) SetRemoteDescription(desc pion.SessionDescription) error {
	if c.remoteHosts == nil || !strings.Contains(desc.SDP, multicastSuffix) {
		return c.PeerConnection.SetRemoteDescription(desc)
	}
	hosts, err := detachMulticastHosts(&desc)
	if err != nil {
		return err
	}
	if err := c.PeerConnection.SetRemoteDescription(desc); err != nil {
		return err
	}
	for _, host := range hosts {
		c.remoteHosts.enqueue(host)
	}
	return nil
}

func detachMulticastHosts(desc *pion.SessionDescription) ([]*namedHost, error) {
	session, err := desc.Unmarshal()
	if err != nil {
		return nil, err
	}
	// Match Pion's ICE transport: only the bundle master (or the first
	// unbundled section) contributes remote candidates.
	group, _ := session.Attribute("group")
	var master string
	if mids, ok := strings.CutPrefix(group, "BUNDLE "); ok {
		master, _, _ = strings.Cut(mids, " ")
	}
	var hosts []*namedHost
	for _, media := range session.MediaDescriptions {
		if mid, _ := media.Attribute("mid"); master != "" && mid != master {
			continue
		}
		kept := media.Attributes[:0]
		for _, attr := range media.Attributes {
			if attr.IsICECandidate() {
				if host := multicastHost(pion.ICECandidateInit{Candidate: attr.Value}); host != nil {
					hosts = append(hosts, host)
					continue
				}
			}
			kept = append(kept, attr)
		}
		media.Attributes = kept
		break
	}
	if len(hosts) > 0 {
		raw, err := session.Marshal()
		if err != nil {
			return nil, err
		}
		desc.SDP = string(raw)
	}
	return hosts, nil
}
