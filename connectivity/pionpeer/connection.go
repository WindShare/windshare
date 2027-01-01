// Package pionpeer binds one Pion PeerConnection to a fixed socket allocation.
// The path owner manages gateway leases, network generations and retries.
package pionpeer

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/hoststun"
	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

// A limit of 30 gives each pair about six seconds at Pion's 200 ms cadence
// without probing unreachable pairs for the entire ICE timeout. Trickled
// candidates can trigger extra rounds and shorten that window.
const directICEMaxBindingRequests uint16 = 30

type MappedEndpoint struct {
	Local    netip.AddrPort
	External netip.AddrPort
	Protocol string
}

var (
	errUnsupportedMappedProtocol = errors.New("unsupported mapped endpoint protocol")
	errInvalidMappedTranslation  = errors.New("mapped endpoint does not belong to attempt socket")
)

func (m MappedEndpoint) validTranslation() bool {
	return m.Local.IsValid() && m.Local.Port() != 0 &&
		m.External.IsValid() && m.External.Port() != 0 && m.External != m.Local &&
		m.External.Addr().Is4() == m.Local.Addr().Is4()
}

func normalizeMappedEndpoint(endpoint MappedEndpoint) (MappedEndpoint, error) {
	protocol := endpoint.Protocol
	if protocol == "" {
		protocol = "udp"
	}
	if protocol != "udp" && protocol != "tcp" {
		return MappedEndpoint{}, errUnsupportedMappedProtocol
	}
	if !endpoint.Local.IsValid() || !endpoint.External.IsValid() {
		return MappedEndpoint{}, errInvalidMappedTranslation
	}
	normalized := MappedEndpoint{
		Local:    netip.AddrPortFrom(endpoint.Local.Addr().Unmap(), endpoint.Local.Port()),
		External: netip.AddrPortFrom(endpoint.External.Addr().Unmap(), endpoint.External.Port()),
		Protocol: protocol,
	}
	if !normalized.validTranslation() {
		return MappedEndpoint{}, errInvalidMappedTranslation
	}
	return normalized, nil
}

// AttemptConfig snapshots startup inputs. CurrentMappings is the only live
// source of supplemental gateway translations for those same sockets.
type AttemptConfig struct {
	ProtocolSessionID   [16]byte
	PeerPathID          [16]byte
	AttemptID           [16]byte
	NetworkGenerationID uint64
	ICEProfileID        string
	ICE                 iceconfig.Connection
	SocketLease         *socketauthority.Lease
	MappedEndpoints     []MappedEndpoint
	// CurrentMappings revalidates the attempt's lease after a gateway wake so
	// late UDP or passive TCP mappings can be delivered via OnSupplementalCandidate.
	CurrentMappings func() []MappedEndpoint
	Observe         func(Event)
	// OnClosed runs once synchronously inside Close after physical teardown and
	// socket lease release, before Close returns to any concurrent caller. It
	// must be lightweight, non-blocking, and must not reenter Connection.Close.
	OnClosed func()
	// allowLoopback is package-private so only local in-package ICE handshake
	// tests can opt into loopback sockets/candidates; production stays RFC 8445.
	allowLoopback bool
}

// The caller may reuse its configuration while this attempt is gathering.
func (request AttemptConfig) snapshot() AttemptConfig {
	request.MappedEndpoints = slices.Clone(request.MappedEndpoints)
	return request
}

type Event struct {
	ProtocolSessionID   [16]byte
	PeerPathID          [16]byte
	AttemptID           [16]byte
	NetworkGenerationID uint64
	ICEProfileID        string
	Milestone           string
	State               string
	Diagnostic          *Diagnostic
	At                  time.Time
	Candidate           *CandidateFacts
	Pair                *PairFacts
}

type Connection struct {
	*pion.PeerConnection
	lease       *socketauthority.Lease
	beforeClose func()
	release     func()
	request     AttemptConfig
	mapped      []MappedEndpoint
	mux         hoststun.Binding
	candidateMu sync.Mutex
	candidates  candidateDispatch
	remoteHosts *remoteHosts
	tcpDisabled bool
	closed      bool
	closeOnce   sync.Once
	closeErr    error
}

// NewPeerConnection acquires an exclusive attempt reference. The caller's path
// lease must remain held if a future fresh attempt is already budgeted.
func NewPeerConnection(configuration pion.Configuration, request AttemptConfig) (*Connection, error) {
	if request.SocketLease == nil || request.ProtocolSessionID != request.SocketLease.SessionID() || request.NetworkGenerationID != request.SocketLease.GenerationID() || request.PeerPathID != request.SocketLease.PathID() {
		return nil, errors.New("provider socket identity mismatch")
	}
	request = request.snapshot()
	lease, err := request.SocketLease.Retain()
	if err != nil {
		return nil, err
	}
	endpoints := lease.Endpoints()
	if err := validateLeaseEndpoints(endpoints, request.allowLoopback); err != nil {
		_ = lease.Close()
		return nil, err
	}
	// Standard RFC 6544 ICE-TCP is optional and best-effort: listener capacity or
	// bind failures degrade cleanly to UDP-only without blocking connectivity.
	tcpFailure := lease.PrepareTCP()
	var tcpEndpoints []netip.AddrPort
	if tcpFailure == nil {
		tcpEndpoints = lease.TCPEndpoints()
	}
	mux, release, err := lease.Claim()
	if err != nil {
		_ = lease.Close()
		return nil, err
	}
	fail := func(err error) (*Connection, error) {
		release()
		_ = lease.Close()
		return nil, err
	}
	mapped, err := mapAttemptEndpoints(request.MappedEndpoints, endpoints, tcpEndpoints)
	if err != nil {
		return fail(err)
	}
	var settings pion.SettingEngine
	settings.SetICEUDPMux(mux)
	settings.SetICEMaxBindingRequests(directICEMaxBindingRequests)
	if request.allowLoopback {
		settings.SetIncludeLoopbackCandidate(true)
	}
	settings.SetIPFilter(localEndpointFilter(endpoints))
	// Resolve names once at our ICE boundary. Pion otherwise retains the
	// name on the selected pair but exposes the IP only to an unrelated filter.
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	configureNetworkTypes(&settings, lease, tcpEndpoints)
	// Pion opens separate ephemeral sockets for discovery URLs. The leased mux owns STUN.
	configuration.ICEServers = nil
	configuration.ICETransportPolicy = pion.ICETransportPolicyAll
	connection := &Connection{lease: lease, release: release, request: request, mapped: mapped, mux: mux, tcpDisabled: len(tcpEndpoints) == 0}
	settings.LoggerFactory = providerLoggerFactory{LoggerFactory: logging.NewDefaultLoggerFactory(), observe: connection.observeDiagnostic}
	pc, err := pion.NewAPI(pion.WithSettingEngine(settings)).NewPeerConnection(configuration)
	if err != nil {
		return fail(err)
	}
	connection.PeerConnection = pc
	connection.remoteHosts = newRemoteHosts(request.AttemptID, pc.AddICECandidate, func() (hostResolver, error) {
		return openMDNS(endpoints, request.allowLoopback)
	})
	connection.beforeClose = connection.remoteHosts.close
	connection.OnICEConnectionStateChange(nil)
	pc.OnConnectionStateChange(func(state pion.PeerConnectionState) { connection.observe("peerconnection", state.String()) })
	connection.OnICECandidate(nil)
	pc.SCTP().Transport().ICETransport().OnSelectedCandidatePairChange(connection.observeSelectedPair)
	if tcpFailure != nil {
		connection.observe("tcp_unavailable", tcpFailure.Error())
	}
	connection.observe("provider_created", "")
	return connection, nil
}

func configureNetworkTypes(settings *pion.SettingEngine, lease *socketauthority.Lease, tcpEndpoints []netip.AddrPort) {
	networks := []pion.NetworkType{pion.NetworkTypeUDP4, pion.NetworkTypeUDP6}
	var hasTCP4, hasTCP6 bool
	for _, endpoint := range tcpEndpoints {
		if endpoint.Addr().Is4() {
			hasTCP4 = true
		} else if endpoint.Addr().Is6() {
			hasTCP6 = true
		}
	}
	if hasTCP4 {
		networks = append(networks, pion.NetworkTypeTCP4)
	}
	if hasTCP6 {
		networks = append(networks, pion.NetworkTypeTCP6)
	}
	if hasTCP4 || hasTCP6 {
		// Keep Pion's default DisableActiveTCP(false): browsers emit only active
		// candidates (ignored by pion/ice) and dial our passive mux, while native
		// peers still dial each other's passive listeners on demand.
		settings.SetICETCPMux(lease.TCP())
	}
	settings.SetNetworkTypes(networks)
}

func validateLeaseEndpoints(endpoints []netip.AddrPort, allowLoopback bool) error {
	if allowLoopback {
		return nil
	}
	for _, endpoint := range endpoints {
		if endpoint.Addr().Unmap().IsLoopback() {
			return errors.New("loopback socket endpoint not permitted")
		}
	}
	return nil
}

func localEndpointFilter(endpoints []netip.AddrPort) func(net.IP) bool {
	return func(ip net.IP) bool {
		for _, endpoint := range endpoints {
			if net.IP(endpoint.Addr().AsSlice()).Equal(ip) {
				return true
			}
		}
		return false
	}
}

// Supplemental mapped candidates travel by trickle, outside Pion's local SDP.
func (c *Connection) LocalDescription() *pion.SessionDescription {
	description := c.PeerConnection.LocalDescription()
	hasSTUN := c.mux != nil && len(c.request.ICE.DiscoveryServers()) != 0
	if description == nil || (len(c.mapped) == 0 && !hasSTUN && !c.hasSupplementalConsumer()) {
		return description
	}
	return &pion.SessionDescription{
		Type: description.Type,
		SDP:  strings.ReplaceAll(description.SDP, "a=end-of-candidates\r\n", ""),
	}
}

func (c *Connection) event(milestone, state string) Event {
	return Event{
		ProtocolSessionID: c.request.ProtocolSessionID, PeerPathID: c.request.PeerPathID, AttemptID: c.request.AttemptID,
		NetworkGenerationID: c.request.NetworkGenerationID, ICEProfileID: c.request.ICEProfileID,
		Milestone: milestone, State: state, At: time.Now(),
	}
}
func (c *Connection) observe(milestone, state string) {
	if c.request.Observe != nil {
		c.request.Observe(c.event(milestone, state))
	}
}

// These wrappers preserve provider observations when consumers install their
// own callbacks. A PC state is recorded as itself, never as an invented DTLS fact.
func (c *Connection) OnICEConnectionStateChange(callback func(pion.ICEConnectionState)) {
	c.PeerConnection.OnICEConnectionStateChange(func(state pion.ICEConnectionState) {
		if state != pion.ICEConnectionStateNew && state != pion.ICEConnectionStateChecking {
			c.stopSupplementalMappings("ice_" + state.String())
		}
		c.observe("ice", state.String())
		if callback != nil {
			callback(state)
		}
	})
}
func (c *Connection) OnConnectionStateChange(callback func(pion.PeerConnectionState)) {
	c.PeerConnection.OnConnectionStateChange(func(state pion.PeerConnectionState) {
		c.observe("peerconnection", state.String())
		if callback != nil {
			callback(state)
		}
	})
}
func (c *Connection) Close() error {
	var publishClosed bool
	c.closeOnce.Do(func() {
		c.candidateMu.Lock()
		c.closed = true
		c.candidates.close()
		c.candidateMu.Unlock()
		if c.beforeClose != nil {
			c.beforeClose()
		}
		c.closeErr = c.PeerConnection.Close()
		c.release()
		c.closeErr = errors.Join(c.closeErr, c.lease.Close())
		if c.request.OnClosed != nil {
			c.request.OnClosed()
		}
		publishClosed = true
	})
	if publishClosed {
		c.candidates.observeClosed(func() { c.observe(ProviderClosed, "") })
	}
	return c.closeErr
}

// PairFacts reports the actual selected pair; caller still owns authenticated
// lane admission and must not infer directness from gathered candidates.
type PairFacts struct {
	LocalType     string
	RemoteType    string
	Protocol      string
	LocalAddress  string
	RemoteAddress string
	LocalPort     uint16
	RemotePort    uint16
	// A reflexive pair may report a public tuple instead of the socket
	// that actually sent the checks. Its base must still match a live bind.
	LocalBase netip.AddrPort
	// The signaled address remains a name for diagnostics. Only the selected
	// connection may use its resolved destination for local route decisions.
	resolvedRemote netip.Addr
	RoundTripTime  time.Duration
}

func (c *Connection) candidatePairFacts(pair *pion.ICECandidatePair) PairFacts {
	facts := PairFacts{
		LocalType: pair.Local.Typ.String(), RemoteType: pair.Remote.Typ.String(),
		Protocol: pair.Local.Protocol.String(), LocalAddress: pair.Local.Address, RemoteAddress: pair.Remote.Address,
		LocalPort: pair.Local.Port, RemotePort: pair.Remote.Port,
	}
	if pair.Local.RelatedPort != 0 {
		if ip, err := netip.ParseAddr(pair.Local.RelatedAddress); err == nil && !ip.IsUnspecified() {
			facts.LocalBase = netip.AddrPortFrom(ip.Unmap(), pair.Local.RelatedPort)
		}
	}
	if pair.Remote.Typ == pion.ICECandidateTypeHost && c.remoteHosts != nil {
		facts.RemoteAddress, facts.resolvedRemote = c.remoteHosts.selected(pair.Remote)
	}
	return facts
}

// SelectedCandidatePair reads the selected pair without racing upstream
// pion/webrtc ICETransport.StartContext. StartContext assigns both gatherer
// and role under ICETransport.lock before unlocking to begin connectivity
// checks, while GetSelectedCandidatePair reads gatherer without that lock.
// Reading Role acquires ICETransport.lock (RLock): ICERoleUnknown means checks
// have not started so no pair can exist, and any assigned role establishes a
// happens-before edge after the gatherer write even while async
// ICEConnectionState notifications still report New.
// Remove this workaround once pion/webrtc upgrades to v5 or a v4 release with
// upstream PR #3732 ("Read the ICE gatherer under the transport lock").
func SelectedCandidatePair(transport *pion.ICETransport) (*pion.ICECandidatePair, error) {
	if transport == nil || transport.Role() == pion.ICERoleUnknown || transport.State() == pion.ICETransportStateClosed {
		return nil, nil
	}
	return transport.GetSelectedCandidatePair()
}

// SelectedCandidatePairStats applies the same ICETransport.lock happens-before
// guard (and PR #3732 removal condition) as SelectedCandidatePair because
// upstream GetSelectedCandidatePairStats also reads ICETransport.gatherer
// without acquiring ICETransport.lock.
func SelectedCandidatePairStats(transport *pion.ICETransport) (pion.ICECandidatePairStats, bool) {
	if transport == nil || transport.Role() == pion.ICERoleUnknown || transport.State() == pion.ICETransportStateClosed {
		return pion.ICECandidatePairStats{}, false
	}
	return transport.GetSelectedCandidatePairStats()
}

func (c *Connection) iceTransport() *pion.ICETransport {
	if c == nil || c.PeerConnection == nil {
		return nil
	}
	sctp := c.SCTP()
	if sctp == nil || sctp.Transport() == nil {
		return nil
	}
	return sctp.Transport().ICETransport()
}

func (c *Connection) SelectedPair() (PairFacts, bool) {
	transport := c.iceTransport()
	pair, err := SelectedCandidatePair(transport)
	if err != nil || pair == nil || pair.Local == nil || pair.Remote == nil {
		return PairFacts{}, false
	}
	facts := c.candidatePairFacts(pair)
	if stats, ok := SelectedCandidatePairStats(transport); ok {
		facts.RoundTripTime = time.Duration(stats.CurrentRoundTripTime * float64(time.Second))
	}
	return facts, true
}

func mapAttemptEndpoints(requested []MappedEndpoint, endpoints, tcpEndpoints []netip.AddrPort) ([]MappedEndpoint, error) {
	mapped := make([]MappedEndpoint, 0, len(requested))
	for _, endpoint := range requested {
		normalized, err := normalizeMappedEndpoint(endpoint)
		if err != nil {
			return nil, err
		}
		bases := endpoints
		if normalized.Protocol == "tcp" {
			if len(tcpEndpoints) == 0 {
				continue
			}
			bases = tcpEndpoints
		}
		if !slices.Contains(bases, normalized.Local) {
			return nil, errInvalidMappedTranslation
		}
		mapped = append(mapped, normalized)
	}
	return mapped, nil
}
