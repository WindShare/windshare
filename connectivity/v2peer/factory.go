// Package v2peer terminates authenticated suite-02 peer-signaling operations at
// the Go sender and owns the corresponding Pion PeerConnections.
package v2peer

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/core/session/turngrant"

	"github.com/windshare/windshare/connectivity/turnsession"
	"github.com/windshare/windshare/core/diagnostics"

	pion "github.com/pion/webrtc/v4"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"

	sendersession "github.com/windshare/windshare/core/session/sendersession"
	transportwebrtc "github.com/windshare/windshare/transport/webrtc"
)

const (
	DefaultSTUNServer                       = "stun:stun.l.google.com:19302"
	DefaultMaxCandidates                    = v2signal.DefaultMaximumCandidates
	DefaultRetiredBindingTTL                = 30 * time.Second
	DefaultMaxRetiredBindings               = 64
	DefaultSenderAttemptObservationCapacity = 256

	maximumConfiguredCandidates             = v2signal.MaximumCandidates
	maximumRetiredBindings                  = 4_096
	maximumSenderAttemptObservationCapacity = 4_096
	handlerEventReserve                     = 16
	rejectedOfferAuthoritySDP               = "v=0\r\n"
	peerPathCapacityFailureMessage          = "Sender peer path capacity exhausted"
)

var (
	ErrConfig           = errors.New("v2 peer sender configuration is invalid")
	ErrProtocol         = errors.New("authenticated v2 peer signaling is invalid")
	ErrAttemptCapacity  = errors.New("v2 peer attempt capacity is exhausted")
	ErrReplayCapacity   = errors.New("v2 peer replay tombstone capacity is exhausted")
	ErrEventCapacity    = errors.New("v2 peer signaling event capacity is exhausted")
	ErrPeerPathRetired  = errors.New("v2 peer path retired")
	ErrPeerPathCapacity = errors.New("v2 peer path membership capacity is exhausted")
	ErrNegotiation      = errors.New("v2 peer negotiation failed")
)

type PeerConnection interface {
	OnICECandidate(func(*pion.ICECandidate))
	OnConnectionStateChange(func(pion.PeerConnectionState))
	OnDataChannel(func(*pion.DataChannel))
	SetRemoteDescription(pion.SessionDescription) error
	CreateAnswer(*pion.AnswerOptions) (pion.SessionDescription, error)
	SetLocalDescription(pion.SessionDescription) error
	LocalDescription() *pion.SessionDescription
	AddICECandidate(pion.ICECandidateInit) error
	Close() error
}

type PeerConnectionFactory interface {
	NewPeerConnection(context.Context, nativepeer.AttemptRequest) (PeerConnection, error)
}

type PeerConnectionFactoryFunc func(pion.Configuration) (PeerConnection, error)

func (function PeerConnectionFactoryFunc) NewPeerConnection(
	_ context.Context, request nativepeer.AttemptRequest,
) (PeerConnection, error) {
	if function == nil {
		return nil, ErrConfig
	}
	return function(request.Configuration)
}

type PeerDataChannel interface {
	protocolsession.FrameChannel
	Opened() <-chan struct{}
	Done() <-chan struct{}
	Err() error
	// Fail records a permanent transport failure without waiting for consumers or
	// physical shutdown. Already accepted inbound frames retain their order;
	// Done and Close remain the logical completion and physical join barriers.
	Fail(error)
}

// DataChannelAdapter installs the channel's callbacks before returning. The
// sender invokes it inside Pion's OnDataChannel callback, before Open and reads;
// implementations must not wait for those events or for protocol admission.
type DataChannelAdapter interface {
	WrapDataChannel(*pion.DataChannel) (PeerDataChannel, error)
}

type DataChannelAdapterFunc func(*pion.DataChannel) (PeerDataChannel, error)

func (function DataChannelAdapterFunc) WrapDataChannel(
	channel *pion.DataChannel,
) (PeerDataChannel, error) {
	if function == nil {
		return nil, ErrConfig
	}
	return function(channel)
}

type Config struct {
	Trace              diagnostics.Sink
	TURNCapacity       *turnsession.Capacity
	TURNProvider       turnsession.Provider
	Native             *nativepeer.NativePeerConnectivity
	Configuration      pion.Configuration
	PeerConnections    PeerConnectionFactory
	DataChannels       DataChannelAdapter
	NegotiationBudget  time.Duration
	AdmissionBudget    time.Duration
	PhaseTimers        PeerPhaseTimerSource
	MaxCandidates      int
	RetiredBindingTTL  time.Duration
	MaxRetiredBindings int
	// MaxPeerPaths bounds stable path watermarks for this protocol session.
	MaxPeerPaths                      int
	SenderAttemptObservationCapacity  int
	PeerDiagnosticObservationCapacity int
	Now                               func() time.Time
}

type Factory struct {
	turnPeers             turnPeerFactory
	trace                 diagnostics.Sink
	turnCapacity          *turnsession.Capacity
	turnProvider          turnsession.Provider
	native                *nativepeer.NativePeerConnectivity
	configuration         pion.Configuration
	peerConnections       PeerConnectionFactory
	dataChannels          DataChannelAdapter
	negotiationBudget     time.Duration
	admissionBudget       time.Duration
	phaseTimers           PeerPhaseTimerSource
	maxCandidates         int
	retiredBindingTTL     time.Duration
	maxRetiredBindings    int
	maxPeerPaths          int
	now                   func() time.Time
	diagnostics           *peerDiagnosticReporter
	senderAttempts        *observationSource[SenderAttemptObservation]
	observationMu         sync.Mutex
	observationsCompleted bool
	observationCompletion SenderObservationCompletion
}

func DefaultConfiguration() pion.Configuration {
	return pion.Configuration{ICEServers: []pion.ICEServer{{URLs: []string{DefaultSTUNServer}}}}
}

func NewFactory(config Config) (*Factory, error) {
	if config.NegotiationBudget < 0 || config.AdmissionBudget < 0 || config.MaxCandidates < 0 ||
		config.RetiredBindingTTL < 0 || config.MaxRetiredBindings < 0 ||
		config.MaxPeerPaths < 0 || config.SenderAttemptObservationCapacity < 0 ||
		config.PeerDiagnosticObservationCapacity < 0 {
		return nil, ErrConfig
	}
	if config.NegotiationBudget == 0 {
		config.NegotiationBudget = DefaultPeerNegotiationBudget
	}
	if config.AdmissionBudget == 0 {
		config.AdmissionBudget = DefaultPeerAdmissionBudget
	}
	if !validPeerPhaseBudgets(config.NegotiationBudget, config.AdmissionBudget) {
		return nil, ErrConfig
	}
	if config.MaxCandidates == 0 {
		config.MaxCandidates = DefaultMaxCandidates
	}
	if config.RetiredBindingTTL == 0 {
		config.RetiredBindingTTL = DefaultRetiredBindingTTL
	}
	if config.MaxRetiredBindings == 0 {
		config.MaxRetiredBindings = DefaultMaxRetiredBindings
	}
	if config.MaxPeerPaths == 0 {
		config.MaxPeerPaths = SenderMaxPeerPaths
	}
	if config.MaxCandidates > maximumConfiguredCandidates ||
		config.MaxRetiredBindings > maximumRetiredBindings ||
		config.MaxRetiredBindings < 1 ||
		config.MaxPeerPaths > SenderMaxPeerPaths ||
		config.MaxPeerPaths < minimumPeerPaths ||
		config.SenderAttemptObservationCapacity > maximumSenderAttemptObservationCapacity ||
		config.PeerDiagnosticObservationCapacity > maximumPeerDiagnosticObservationCapacity {
		return nil, ErrConfig
	}
	if config.PhaseTimers == nil {
		config.PhaseTimers = systemPeerPhaseTimerSource{}
	}
	if config.Native == nil {
		return nil, ErrConfig
	}
	if config.DataChannels == nil {
		config.DataChannels = DataChannelAdapterFunc(func(channel *pion.DataChannel) (PeerDataChannel, error) {
			return transportwebrtc.NewChannel(channel)
		})
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	senderAttempts, err := newObservationSource[SenderAttemptObservation](
		config.SenderAttemptObservationCapacity,
	)
	if err != nil {
		return nil, errors.Join(ErrConfig, err)
	}
	diagnostics, err := newPeerDiagnosticReporter(config.PeerDiagnosticObservationCapacity)
	if err != nil {
		return nil, errors.Join(ErrConfig, err)
	}
	if config.TURNCapacity == nil {
		config.TURNCapacity = turnsession.NewCapacity()
	}
	factory := &Factory{
		trace: config.Trace, turnPeers: newTURNPeerFactory(config.Native), turnCapacity: config.TURNCapacity, turnProvider: config.TURNProvider,
		native:        config.Native,
		configuration: config.Configuration, peerConnections: config.PeerConnections,
		dataChannels:      config.DataChannels,
		negotiationBudget: config.NegotiationBudget, admissionBudget: config.AdmissionBudget,
		phaseTimers: config.PhaseTimers, maxCandidates: config.MaxCandidates,
		retiredBindingTTL: config.RetiredBindingTTL, maxRetiredBindings: config.MaxRetiredBindings,
		maxPeerPaths:   config.MaxPeerPaths,
		now:            config.Now,
		diagnostics:    diagnostics,
		senderAttempts: senderAttempts,
	}
	return factory, nil
}

func (factory *Factory) SenderAttemptObservations() <-chan SenderAttemptObservation {
	if factory == nil {
		return nil
	}
	return factory.senderAttempts.observations()
}

func (factory *Factory) PeerDiagnostics() <-chan PeerDiagnosticObservation {
	if factory == nil {
		return nil
	}
	return factory.diagnostics.observations()
}

func (factory *Factory) NewSenderPeerHandler(
	session sendersession.PeerSession,
) (sendersession.PeerHandler, error) {
	if factory == nil || session == nil || session.ShareInstance().IsZero() || session.ProtocolSessionID().IsZero() {
		return nil, ErrConfig
	}
	capacity := SenderMaxActivePeerAttemptsPerSession*(factory.maxCandidates+3) + handlerEventReserve
	return &senderHandler{
		turn:    turnsession.NewSender(turngrant.Trace{Sink: factory.trace, Session: session.ProtocolSessionID()}, factory.turnProvider, factory.now),
		factory: factory, session: session, events: make(chan handlerEvent, capacity),
		attempts:          make(map[protocolsession.OperationID]*peerAttempt),
		inFlight:          make(map[v2signal.PeerPathID]*peerAttempt),
		turnPaths:         make(map[v2signal.PeerPathID]senderTURNPath),
		evidenceAuthority: newSenderEvidenceAuthority(factory.maxPeerPaths),
		retiredOperations: make(map[protocolsession.OperationID]retiredBinding),
		retiredBindings:   make(map[v2signal.Binding]retiredBinding),
	}, nil
}

// CompleteObservations cuts sender-attempt admission before publishing its final
// capacity fact and cutting diagnostics. Callers must first stop every handler;
// the cut proves producer state, not consumer execution or quiescence.
func (factory *Factory) CompleteObservations() SenderObservationCompletion {
	if factory == nil {
		return SenderObservationCompletion{}
	}
	factory.observationMu.Lock()
	defer factory.observationMu.Unlock()
	if factory.observationsCompleted {
		return factory.observationCompletion
	}
	attempts := factory.senderAttempts.completeObservations()
	factory.diagnostics.reportCount(
		PeerDiagnosticSenderAttempt,
		PeerDiagnosticStreamCapacity,
		attempts.Loss.CapacityDropped,
	)
	factory.observationCompletion = SenderObservationCompletion{
		Attempts:    attempts,
		Diagnostics: factory.diagnostics.completeObservations(),
	}
	factory.observationsCompleted = true
	return factory.observationCompletion
}

func (factory *Factory) BeginOperationContinuation(
	requestKind protocolsession.MessageKind,
	canonicalRequestBody []byte,
) (protocolsession.OperationContinuationContract, bool, error) {
	if factory == nil {
		return nil, false, ErrConfig
	}
	classifier := v2signal.OperationContinuationClassifier{
		MaximumCandidates: factory.maxCandidates,
	}
	contract, tracked, err := classifier.BeginOperationContinuation(requestKind, canonicalRequestBody)
	if err == nil || requestKind != protocolsession.MessagePeerOffer {
		return contract, tracked, err
	}
	binding, recovered := recoverOfferBinding(canonicalRequestBody)
	if !recovered {
		return contract, tracked, err
	}
	// OperationTable must admit the generation before the sender handler can
	// publish its rejection. Rebuilding only the continuation contract from a
	// canonical placeholder preserves v2signal's single binding/scope owner while
	// leaving the malformed original body for the handler to reject and observe.
	offer := v2signal.Offer{
		Binding: binding,
		SDP:     rejectedOfferAuthoritySDP,
	}
	if binding.Purpose == v2signal.TURNRelay {
		offer.TURNGrantID[0] = 1
	}
	placeholder, encodeErr := v2signal.EncodeOffer(offer)
	if encodeErr != nil {
		return nil, true, errors.Join(err, encodeErr)
	}
	return classifier.BeginOperationContinuation(requestKind, placeholder)
}

func (factory *Factory) ClassifyUnboundOperationContinuation(
	kind protocolsession.MessageKind,
	canonicalBody []byte,
) (protocolsession.OperationContinuationScope, bool, error) {
	if factory == nil {
		return protocolsession.OperationContinuationScope{}, false, ErrConfig
	}
	return (v2signal.OperationContinuationClassifier{
		MaximumCandidates: factory.maxCandidates,
	}).ClassifyUnboundOperationContinuation(kind, canonicalBody)
}

type handlerEventKind uint8

const (
	handlerOffer handlerEventKind = iota + 1
	handlerCandidate
	handlerReject
	handlerCancel
	handlerRetireSignaling
)

type handlerEvent struct {
	kind         handlerEventKind
	op           protocolsession.Operation
	offer        v2signal.Offer
	candidate    v2signal.Candidate
	offerBinding *v2signal.Binding
	rejection    *peerOperationRejection
	completed    chan error
}

type senderHandler struct {
	turn    *turnsession.Sender
	factory *Factory
	session sendersession.PeerSession
	events  chan handlerEvent
	inboxMu sync.Mutex
	closed  bool
	ingress sync.WaitGroup

	mu        sync.Mutex
	attempts  map[protocolsession.OperationID]*peerAttempt
	inFlight  map[v2signal.PeerPathID]*peerAttempt
	turnPaths map[v2signal.PeerPathID]senderTURNPath
	// Evidence identity is scoped to the ProtocolSession, while replay
	// tombstones intentionally expire. Keeping these authorities separate is
	// what makes one (session,path,attempt,side) stream terminal exactly once.
	evidenceAuthority  senderEvidenceAuthority
	retiredOperations  map[protocolsession.OperationID]retiredBinding
	retiredBindings    map[v2signal.Binding]retiredBinding
	replayBlockedUntil time.Time
	stopping           bool
	runtimeContext     context.Context
	work               sync.WaitGroup
	closeSessionOnce   sync.Once
}

type retiredBinding struct {
	operation protocolsession.OperationID
	binding   v2signal.Binding
	expiresAt time.Time
}

func (handler *senderHandler) HandleMessage(
	ctx context.Context,
	op protocolsession.Operation,
	message protocolsession.Message,
) error {
	if !handler.beginIngress() {
		return context.Canceled
	}
	defer handler.ingress.Done()
	return handler.handleMessage(ctx, op, message)
}

func (handler *senderHandler) handleMessage(
	ctx context.Context,
	op protocolsession.Operation,
	message protocolsession.Message,
) error {
	operationID, ok := message.OperationID()
	if !ok || operationID.IsZero() {
		return errors.Join(ErrProtocol, protocolsession.ErrInvalidOperationID)
	}
	if op.IsZero() || op.ID() != operationID {
		return errors.Join(ErrProtocol, protocolsession.ErrUnknownOperation)
	}
	event := handlerEvent{op: op}
	var err error
	switch message.Kind() {
	case protocolsession.MessagePeerOffer:
		event.kind = handlerOffer
		event.offer, err = v2signal.DecodeOffer(message.Body())
		if err != nil {
			event.kind = handlerReject
			if binding, recovered := recoverOfferBinding(message.Body()); recovered {
				event.offerBinding = &binding
			}
			event.rejection = &peerOperationRejection{
				code: protocolsession.PeerOperationCodeNegotiation, message: peerNegotiationFailureMessage, cause: err,
			}
		}
	case protocolsession.MessagePeerCandidate:
		event.kind = handlerCandidate
		event.candidate, err = v2signal.DecodeCandidate(message.Body())
		if err != nil {
			event.kind = handlerReject
			event.rejection = &peerOperationRejection{
				code: protocolsession.PeerOperationCodeCandidates, message: peerCandidateFailureMessage, cause: err,
			}
		}
	default:
		return errors.Join(ErrProtocol, protocolsession.ErrUnknownMessageKind)
	}
	if !op.IsActive() {
		return handler.terminalizeUnstartedOffer(event, handler.unstartedOfferFailure())
	}
	if err := handler.enqueue(ctx, event); err != nil {
		if errors.Is(err, ErrEventCapacity) {
			return handler.rejectOperation(
				ctx, op, rejectionForEvent(event, err), offerBindingForEvent(event),
			)
		}
		return errors.Join(err, handler.terminalizeUnstartedOffer(event, handler.unstartedOfferFailure()))
	}
	return nil
}

func (handler *senderHandler) beginIngress() bool {
	handler.inboxMu.Lock()
	defer handler.inboxMu.Unlock()
	if handler.closed {
		return false
	}
	handler.ingress.Add(1)
	return true
}

func (handler *senderHandler) Cancel(
	ctx context.Context,
	op protocolsession.Operation,
) error {
	return handler.dispatchOperationLifecycle(ctx, op, handlerCancel)
}

func (handler *senderHandler) RetireSignaling(
	ctx context.Context,
	op protocolsession.Operation,
) error {
	return handler.dispatchOperationLifecycle(ctx, op, handlerRetireSignaling)
}

func (handler *senderHandler) dispatchOperationLifecycle(
	ctx context.Context,
	op protocolsession.Operation,
	kind handlerEventKind,
) error {
	if op.ID().IsZero() {
		return errors.Join(ErrProtocol, protocolsession.ErrInvalidOperationID)
	}
	if op.IsZero() {
		return errors.Join(ErrProtocol, protocolsession.ErrUnknownOperation)
	}
	if !op.IsCurrent() {
		return nil
	}
	completed := make(chan error, 1)
	if err := handler.enqueueCancellation(ctx, handlerEvent{
		kind: kind, op: op, completed: completed,
	}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-completed:
		return err
	}
}

func (handler *senderHandler) enqueueCancellation(ctx context.Context, event handlerEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	handler.inboxMu.Lock()
	defer handler.inboxMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if handler.closed {
		return context.Canceled
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case handler.events <- event:
		return nil
	default:
		return ErrEventCapacity
	}
}

func (handler *senderHandler) enqueue(ctx context.Context, event handlerEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	handler.inboxMu.Lock()
	defer handler.inboxMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if handler.closed {
		return context.Canceled
	}
	select {
	case handler.events <- event:
		return nil
	default:
		return ErrEventCapacity
	}
}

func (handler *senderHandler) Run(ctx context.Context) error {
	handler.mu.Lock()
	handler.runtimeContext = ctx
	handler.mu.Unlock()
	defer handler.stopAll()
	defer handler.runSessionControls(ctx)()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event := <-handler.events:
			if err := handler.handleRunEvent(ctx, event); err != nil {
				return err
			}
		}
	}
}

func (handler *senderHandler) handleRunEvent(ctx context.Context, event handlerEvent) error {
	if event.kind != handlerCancel && event.kind != handlerRetireSignaling && !event.op.IsZero() && !event.op.IsActive() {
		terminalErr := handler.terminalizeUnstartedOffer(event, handler.unstartedOfferFailure())
		if event.completed != nil {
			event.completed <- nil
		}
		return terminalErr
	}
	var err error
	var rejected *peerOperationRejection
	switch event.kind {
	case handlerOffer:
		err = handler.startAttempt(ctx, event.op, event.offer)
		if err != nil {
			rejected = rejectionForEvent(event, err)
		}
	case handlerCandidate:
		err = handler.acceptCandidate(event.op.ID(), event.candidate)
		if err != nil {
			rejected = &peerOperationRejection{
				code:    protocolsession.PeerOperationCodeCandidates,
				message: peerCandidateFailureMessage,
				cause:   err,
			}
		}
	case handlerReject:
		rejected = event.rejection
	case handlerCancel:
		err = handler.cancelAttempt(ctx, event.op.ID())
	case handlerRetireSignaling:
		err = handler.retireAttemptSignaling(ctx, event.op.ID())
	default:
		return ErrProtocol
	}
	if event.completed != nil {
		event.completed <- err
	}
	if rejected != nil {
		return handler.rejectOperation(
			ctx, event.op, rejected, offerBindingForEvent(event),
		)
	}
	if err != nil && ctx.Err() != nil {
		return err
	}
	if err != nil {
		handler.factory.reportDiagnostic(PeerDiagnosticSenderAttempt, PeerDiagnosticCleanupResidue)
	}
	return nil
}

var _ sendersession.PeerHandlerFactory = (*Factory)(nil)
var _ sendersession.PeerHandler = (*senderHandler)(nil)

func (factory *Factory) ClassifyPeerAttemptContinuation(kind protocolsession.MessageKind, body []byte) (protocolsession.PeerAttemptBinding, bool, error) {
	return (v2signal.OperationContinuationClassifier{}).ClassifyPeerAttemptContinuation(kind, body)
}

func (factory *Factory) NativeConnectivity() *nativepeer.NativePeerConnectivity {
	return factory.native
}
