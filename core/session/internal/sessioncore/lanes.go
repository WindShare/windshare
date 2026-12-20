package sessioncore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/internal/lanewriter"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/requestlane"
)

var (
	ErrLaneUnavailable = errors.New("session runtime has no usable lane")
	ErrLaneStale       = errors.New("session runtime lane epoch is stale")
)

type RuntimeLane struct {
	requests  *requestlane.Lane
	identity  session.LaneIdentity
	channel   protocolsession.FrameChannel
	writer    *lanewriter.Writer
	validator protocolsession.InboundMessageValidator
	sealer    *protocolsession.EnvelopeSealer
	opener    *protocolsession.EnvelopeOpener

	ctx          context.Context
	cancel       context.CancelFunc
	retired      chan struct{}
	done         chan struct{}
	closeOnce    sync.Once
	cryptoOnce   sync.Once
	retireOnce   sync.Once
	completeOnce sync.Once
	started      bool
	closing      bool
}

// selectedLane is an immutable dependency snapshot captured while the lane registry is
// locked. Natural detach may clear the mutable RuntimeLane owner immediately
// after selection; callers retain these concrete dependencies long enough to
// observe a stopped writer or closed channel instead of racing a nil reference.
type selectedLane struct {
	identity session.LaneIdentity
	channel  protocolsession.FrameChannel
	writer   *lanewriter.Writer
	retired  <-chan struct{}
	done     <-chan struct{}
}

func (lane *RuntimeLane) usableLocked() bool {
	return lane != nil && !lane.closing && lane.writer != nil && lane.writer.Accepting() &&
		lane.channel != nil && lane.done != nil
}

// activeLocked reports whether this lane still keeps session lifetime alive.
// A lane delivering an admitted terminal frame is no longer usable for new
// traffic, but sibling retirement must not cancel its context before delivery.
func (lane *RuntimeLane) activeLocked() bool {
	return lane != nil && !lane.closing && lane.writer != nil && lane.writer.Active() &&
		lane.channel != nil && lane.done != nil
}

func (lane *RuntimeLane) closeChannel() {
	if lane != nil {
		lane.closeChannelReference(lane.channel)
	}
}

func (lane *RuntimeLane) closeChannelReference(channel protocolsession.FrameChannel) {
	if lane == nil || channel == nil {
		return
	}
	lane.closeOnce.Do(func() {
		// Once started, the pump retains sole read ownership through Close.
		if lane.started {
			_ = channel.Close()
		} else {
			_ = framechannel.CloseAndDrain(channel)
		}
	})
}

func (lane *RuntimeLane) destroyCrypto() {
	if lane == nil {
		return
	}
	lane.cryptoOnce.Do(func() {
		lane.sealer.Destroy()
		lane.opener.Destroy()
		lane.sealer = nil
		lane.opener = nil
	})
}

func (lane *RuntimeLane) releaseRuntimeReferences() {
	if lane == nil {
		return
	}
	lane.destroyCrypto()
	lane.writer = nil
	lane.validator = nil
	lane.channel = nil
	lane.ctx = nil
	lane.cancel = nil
}

type runtimeLanes struct {
	runtime *Runtime

	mu     sync.Mutex
	active map[uint32]*RuntimeLane
	// draining retains exact-epoch completion channels between leaving active
	// and completeLane closing lane.done (after physical transport Close), so
	// DetachLane and LaneDone remain reliable teardown barriers without delaying
	// failover behind slow transport shutdown.
	draining map[session.LaneIdentity]<-chan struct{}
	// Lane IDs are reusable logical slots, bounded by the issuing LaneRegistry.
	// Retaining their epochs and order across physical detach rejects stale owners
	// and keeps replacement channels selectable without appending duplicate slots.
	latestEpochByID map[uint32]uint32
	logicalOrder    []uint32
	nextSlot        uint64
	started         bool
	terminalFanout  bool
	stopping        bool
	wait            sync.WaitGroup
	onDetach        func(session.LaneIdentity)
	queuedContent   func(session.LaneIdentity) time.Duration

	terminalMu       sync.Mutex
	terminalAdmitted bool
}

func newRuntimeLanes(runtime *Runtime) *runtimeLanes {
	return &runtimeLanes{
		runtime:         runtime,
		active:          make(map[uint32]*RuntimeLane),
		draining:        make(map[session.LaneIdentity]<-chan struct{}),
		latestEpochByID: make(map[uint32]uint32),
	}
}

func (lanes *runtimeLanes) add(
	identity session.LaneIdentity,
	channel protocolsession.FrameChannel,
	validator protocolsession.InboundMessageValidator,
	initial bool,
) (*RuntimeLane, error) {
	return lanes.addWithAdmission(identity, channel, validator, initial, nil)
}

func (lanes *runtimeLanes) addWithAdmission(
	identity session.LaneIdentity,
	channel protocolsession.FrameChannel,
	validator protocolsession.InboundMessageValidator,
	initial bool,
	admit func(*RuntimeLane) error,
) (*RuntimeLane, error) {
	if lanes == nil || !identity.Valid(initial) || channel == nil || validator == nil {
		return nil, session.ErrRuntimeConfig
	}
	lane, err := lanes.build(identity, channel, validator)
	if err != nil {
		return nil, err
	}

	lanes.mu.Lock()
	var rejection error
	previous, seen := lanes.latestEpochByID[identity.ID]
	switch {
	case lanes.stopping, !initial && (lanes.terminalFanout || !lanes.hasUsableLocked()):
		rejection = session.ErrRuntimeClosed
	case lanes.active[identity.ID].activeLocked():
		rejection = ErrLaneUnavailable
	case seen && identity.Epoch <= previous:
		rejection = ErrLaneStale
	}
	if rejection == nil {
		lane.requests = requestlane.New(requestlane.InitialResponse)
		if admit != nil {
			rejection = admit(lane)
		}
	}
	if rejection != nil {
		lanes.mu.Unlock()
		lane.closeChannel()
		lane.releaseRuntimeReferences()
		return nil, rejection
	}
	// Register a closing or stopped predecessor in draining atomically with
	// publishing its replacement so finishLane skipping the overwritten slot
	// never drops LaneDone or DetachLane teardown barriers.
	replaced := lanes.active[identity.ID]
	var replacedStarted bool
	var replacedCancel context.CancelFunc
	var replacedChannel protocolsession.FrameChannel
	if replaced != nil {
		replaced.closing = true
		lanes.draining[replaced.identity] = replaced.done
		replacedStarted, replacedCancel, replacedChannel = replaced.started, replaced.cancel, replaced.channel
	}
	lanes.active[identity.ID] = lane
	lanes.latestEpochByID[identity.ID] = identity.Epoch
	if !seen {
		lanes.logicalOrder = append(lanes.logicalOrder, identity.ID)
	}
	if lanes.started {
		lanes.startLocked(lane)
	}
	lanes.mu.Unlock()
	if replaced != nil {
		if replacedStarted {
			if replacedCancel != nil {
				replacedCancel()
			}
		} else {
			replaced.closeChannelReference(replacedChannel)
			lanes.completeLane(replaced)
		}
	}
	return lane, nil
}

func (lanes *runtimeLanes) build(
	identity session.LaneIdentity,
	channel protocolsession.FrameChannel,
	validator protocolsession.InboundMessageValidator,
) (*RuntimeLane, error) {
	if validator == nil {
		return nil, protocolsession.ErrNilRuntimeDependency
	}
	outboundDirection, err := lanes.runtime.role.OutboundDirection()
	if err != nil {
		return nil, err
	}
	inboundDirection, _ := lanes.runtime.role.InboundDirection()
	outboundBinding := protocolsession.EnvelopeBinding{
		ShareInstance: lanes.runtime.share, ProtocolSessionID: lanes.runtime.sessionID,
		LaneID: identity.ID, LaneEpoch: identity.Epoch, Direction: outboundDirection,
	}
	inboundBinding := outboundBinding
	inboundBinding.Direction = inboundDirection
	sealer, err := protocolsession.NewEnvelopeSealer(
		trafficKey(lanes.runtime.keys, outboundDirection), outboundBinding, lanes.runtime.random,
	)
	if err != nil {
		return nil, err
	}
	opener, err := protocolsession.NewEnvelopeOpener(trafficKey(lanes.runtime.keys, inboundDirection), inboundBinding)
	if err != nil {
		sealer.Destroy()
		return nil, err
	}
	writer, err := lanewriter.New(channel, sealer)
	if err != nil {
		sealer.Destroy()
		opener.Destroy()
		return nil, err
	}
	return &RuntimeLane{
		identity: identity, channel: channel, writer: writer, validator: validator,
		sealer: sealer, opener: opener, retired: make(chan struct{}), done: make(chan struct{}),
	}, nil
}

func (lanes *runtimeLanes) start() {
	lanes.mu.Lock()
	if lanes.started || lanes.stopping {
		lanes.mu.Unlock()
		return
	}
	lanes.started = true
	for _, lane := range lanes.active {
		lanes.startLocked(lane)
	}
	lanes.mu.Unlock()
}

func (lanes *runtimeLanes) startLocked(lane *RuntimeLane) {
	if lane.started || !lane.usableLocked() {
		return
	}
	lane.started = true
	lane.ctx, lane.cancel = context.WithCancel(lanes.runtime.ctx)
	lanes.wait.Add(1)
	go lanes.run(lane)
}

type laneRunResult struct {
	component string
	err       error
}

func (lanes *runtimeLanes) run(lane *RuntimeLane) {
	defer lanes.wait.Done()
	results := make(chan laneRunResult, 2)
	closed := make(chan struct{})
	drained := make(chan struct{})
	go func() { results <- laneRunResult{component: "writer", err: lane.writer.Run(lane.ctx)} }()
	go func() {
		defer close(drained)
		receive := lane.channel.Recv()
		err := lanes.runPump(lane.ctx, lane, receive)
		// Publish the pump result before waiting for Close. The writer may
		// itself need transport shutdown to finish an in-flight send.
		results <- laneRunResult{component: "pump", err: err}
		framechannel.DrainUntilClosed(receive, closed)
	}()
	first := <-results
	// Cancel runtime lifetime as soon as a fatal inbound pump result arrives
	// instead of waiting for an in-flight lane writer send to unwind first.
	lanes.terminateFatalPump(first)
	lanes.markClosing(lane)
	lane.cancel()
	go func() {
		defer close(closed)
		lane.closeChannel()
	}()
	second := <-results
	lanes.retireRun(lane, first, second)
	<-drained
	lanes.completeLane(lane)
}

func (lanes *runtimeLanes) runPump(ctx context.Context, lane *RuntimeLane, receive <-chan framechannel.Frame) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case frame, ok := <-receive:
			if !ok {
				return nil
			}
			if err := lanes.acceptFrame(lane, frame); err != nil {
				return err
			}
		}
	}
}

func (lanes *runtimeLanes) acceptFrame(lane *RuntimeLane, frame framechannel.Frame) error {
	// framechannel.Channel.Recv transfers sole ownership of each inbound frame
	// buffer to the lane pump, so decrypting in place avoids a per-fragment
	// plaintext allocation without aliasing transport storage.
	opened, err := lane.opener.OpenMessageOwned(frame)
	if err != nil {
		return lanes.rejectInboundLocally(err)
	}
	message := opened.Message
	validation, err := lane.validator.ValidateInbound(message)
	if err != nil {
		return lanes.rejectInboundLocally(fmt.Errorf("%w: %w", protocolsession.ErrInboundSemantic, err))
	}
	if validation.HasOperationViolation() {
		violation := validation.OperationViolation()
		bound, routeErr := lanes.runtime.inbound.RouteAuthenticatedOperationViolation(message, violation)
		cause := fmt.Errorf(
			"%w: code=%d bound=%t",
			protocolsession.ErrAuthenticatedOperationViolation,
			violation.Code(),
			bound,
		)
		if routeErr != nil {
			cause = fmt.Errorf("%w: route violation: %w", cause, routeErr)
		}
		if violation.Code() == protocolsession.AuthenticatedOperationViolationMalformedPeerControl &&
			bound && routeErr == nil {
			return nil
		}
		return lanes.rejectInboundLocally(cause)
	}
	if message.Kind() == protocolsession.MessageSessionTerminal {
		return lanes.acceptSessionTerminal(message)
	}
	disposition, err := lanes.runtime.inbound.RouteInbound(lane.identity, message)
	if err != nil {
		return lanes.rejectInboundLocally(fmt.Errorf("%w: %w", protocolsession.ErrInboundRejected, err))
	}
	if disposition == protocolsession.OperationBelowReplayWindow {
		lanes.respondBelowReplayWindow(lane.identity, message)
		return nil
	}
	return nil
}

func (lanes *runtimeLanes) respondBelowReplayWindow(preferred session.LaneIdentity, request protocolsession.Message) {
	id, ok := request.OperationID()
	if !ok {
		return
	}
	body, err := protocolsession.EncodeOperationRetry(protocolsession.OperationRetryReasonReplayWindow)
	if err != nil {
		return
	}
	reply, err := protocolsession.NewMessage(protocolsession.MessageOperationRetry, &id, body)
	if err != nil {
		return
	}
	status := sessionobs.SendStatusNotSent
	target := preferred
	// Use non-blocking control enqueue so replying to a delayed request can
	// never stall inbound pumps or deferred promotion behind outbound backpressure.
	// Try the originating lane when still usable; otherwise scan remaining usable
	// lanes without re-selecting it, and drop best-effort when all queues are full.
	if selected, selectErr := lanes.selectLane(&preferred); selectErr == nil &&
		selected.writer != nil && selected.writer.EnqueueControl(reply, nil) == nil {
		target = selected.identity
		status = sessionobs.SendStatusConfirmed
	} else if !lanes.runtime.Stopping() {
		for _, fallback := range lanes.snapshot() {
			if fallback.identity == preferred || fallback.writer == nil {
				continue
			}
			if fallback.writer.EnqueueControl(reply, nil) == nil {
				target = fallback.identity
				status = sessionobs.SendStatusConfirmed
				break
			}
		}
	}
	if lanes.runtime.protocolOperationTracingEnabled() {
		lanes.runtime.traceProtocolOperation(sessionobs.ProtocolOperationObservation{
			Stage:                  sessionobs.ProtocolOperationSenderRequestBelowWindow,
			OperationID:            id,
			RequestKind:            request.Kind(),
			ResponseKind:           protocolsession.MessageOperationRetry,
			HasResponse:            true,
			Lane:                   target,
			HasLane:                target.Valid(true),
			HasSend:                true,
			SendStatus:             status,
			UsableLanesAtSelection: lanes.usableCount(),
			Cause:                  sessionobs.ProtocolOperationCauseReplayWindow,
		})
	}
}

func (lanes *runtimeLanes) retireRun(lane *RuntimeLane, results ...laneRunResult) {
	lanes.terminateFatalPump(results...)
	lanes.retireLane(lane)
}

func (lanes *runtimeLanes) finishLane(lane *RuntimeLane) {
	lanes.mu.Lock()
	if lanes.active[lane.identity.ID] == lane {
		delete(lanes.active, lane.identity.ID)
		lanes.draining[lane.identity] = lane.done
	}
	hook := lanes.onDetach
	lastActive := !lanes.stopping && !lanes.hasActiveLocked()
	var claim TerminationClaim
	if lastActive {
		claim, _ = lanes.runtime.claimTermination(TerminationPathsExhausted, nil)
	}
	lanes.mu.Unlock()
	if hook != nil {
		hook(lane.identity)
	}
	if lastActive {
		lanes.runtime.cancelContext()
		claim.Publish()
	}
}

func (lanes *runtimeLanes) retireLane(lane *RuntimeLane) {
	lane.retireOnce.Do(func() {
		lane.destroyCrypto()
		lanes.finishLane(lane)
		close(lane.retired)
	})
}

func (lanes *runtimeLanes) completeLane(lane *RuntimeLane) {
	if lane == nil {
		return
	}
	lane.completeOnce.Do(func() {
		lanes.retireLane(lane)
		lane.releaseRuntimeReferences()
		lanes.mu.Lock()
		delete(lanes.draining, lane.identity)
		lanes.mu.Unlock()
		close(lane.done)
	})
}

func (lanes *runtimeLanes) markClosing(lane *RuntimeLane) {
	lanes.mu.Lock()
	if lanes.active[lane.identity.ID] == lane {
		lane.closing = true
	}
	lanes.mu.Unlock()
}

func (lanes *runtimeLanes) hasUsable() bool {
	lanes.mu.Lock()
	defer lanes.mu.Unlock()
	return !lanes.stopping && lanes.hasUsableLocked()
}

func (lanes *runtimeLanes) hasUsableLocked() bool {
	for _, lane := range lanes.active {
		if lane.usableLocked() {
			return true
		}
	}
	return false
}

func (lanes *runtimeLanes) hasActiveLocked() bool {
	for _, lane := range lanes.active {
		if lane.activeLocked() {
			return true
		}
	}
	return false
}

func (lanes *runtimeLanes) usableCount() uint32 {
	if lanes == nil {
		return 0
	}
	lanes.mu.Lock()
	defer lanes.mu.Unlock()
	if lanes.stopping {
		return 0
	}
	var count uint32
	for _, lane := range lanes.active {
		if lane.usableLocked() && count != ^uint32(0) {
			count++
		}
	}
	return count
}

func (lanes *runtimeLanes) selectLane(preferred *session.LaneIdentity) (selectedLane, error) {
	if preferred != nil {
		lanes.mu.Lock()
		defer lanes.mu.Unlock()
		return lanes.selectLaneLocked(preferred, nil)
	}
	return lanes.selectLaneExcluding(nil)
}

func (lanes *runtimeLanes) selectLaneExcluding(excluded map[session.LaneIdentity]struct{}) (selectedLane, error) {
	lanes.mu.Lock()
	defer lanes.mu.Unlock()
	return lanes.selectLaneLocked(nil, excluded)
}

func (lanes *runtimeLanes) selectLaneLocked(
	preferred *session.LaneIdentity,
	excluded map[session.LaneIdentity]struct{},
) (selectedLane, error) {
	if lanes.stopping || lanes.runtime.Stopping() {
		return selectedLane{}, session.ErrRuntimeClosed
	}
	if preferred != nil {
		lane := lanes.active[preferred.ID]
		_, blocked := excluded[*preferred]
		if !lane.usableLocked() || lane.identity != *preferred || blocked {
			return selectedLane{}, ErrLaneUnavailable
		}
		return lane.selected(), nil
	}
	if len(lanes.logicalOrder) == 0 {
		return selectedLane{}, ErrLaneUnavailable
	}
	for scanned := 0; scanned < len(lanes.logicalOrder); scanned++ {
		index := int(lanes.nextSlot % uint64(len(lanes.logicalOrder)))
		lanes.nextSlot++
		lane := lanes.active[lanes.logicalOrder[index]]
		if lane.usableLocked() {
			if _, blocked := excluded[lane.identity]; blocked {
				continue
			}
			return lane.selected(), nil
		}
	}
	return selectedLane{}, ErrLaneUnavailable
}

// selectRequestLane picks the lowest-latency lane for managed receiver requests
// under the registry lock so concurrent callers observe each other's pending work.
func (lanes *runtimeLanes) selectRequestLane(
	preferred *session.LaneIdentity,
	kind protocolsession.MessageKind,
) (selectedLane, *requestlane.Reservation, requestlane.Estimate, error) {
	if preferred != nil || !requestlane.Managed(kind) {
		selected, err := lanes.selectLane(preferred)
		return selected, nil, requestlane.Estimate{}, err
	}
	lanes.mu.Lock()
	defer lanes.mu.Unlock()
	if lanes.stopping || lanes.runtime.Stopping() {
		return selectedLane{}, nil, requestlane.Estimate{}, session.ErrRuntimeClosed
	}
	now := lanes.runtime.now()
	var best *RuntimeLane
	var estimate requestlane.Estimate
	for _, id := range lanes.logicalOrder {
		lane := lanes.active[id]
		if !lane.usableLocked() {
			continue
		}
		var queued time.Duration
		if lanes.queuedContent != nil {
			queued = lanes.queuedContent(lane.identity)
		}
		candidate := lane.requests.Estimate(kind, now, queued)
		if best == nil || candidate.Expected < estimate.Expected {
			best, estimate = lane, candidate
		}
	}
	if best == nil {
		return selectedLane{}, nil, requestlane.Estimate{}, ErrLaneUnavailable
	}
	return best.selected(), best.requests.Reserve(kind, now), estimate, nil
}

func (lane *RuntimeLane) selected() selectedLane {
	return selectedLane{
		identity: lane.identity,
		channel:  lane.channel,
		writer:   lane.writer,
		retired:  lane.retired,
		done:     lane.done,
	}
}

// markSelectedClosing eagerly removes a dying lane from future selection while
// its writer/pump exits. Callers must only invoke this after a lane-loss fault
// (ErrWriterStopped or *lanewriter.DeliveryError), never on live-lane queue
// backpressure, because closing is irreversible and does not stop lanes.run.
func (lanes *runtimeLanes) markSelectedClosing(selected selectedLane) {
	lanes.mu.Lock()
	lane := lanes.active[selected.identity.ID]
	if lane != nil && lane.identity == selected.identity && lane.writer == selected.writer &&
		!lane.writer.DeliveringTerminal() {
		lane.closing = true
	}
	lanes.mu.Unlock()
}

func (lanes *runtimeLanes) detach(identity session.LaneIdentity) bool {
	lanes.mu.Lock()
	lane := lanes.active[identity.ID]
	if lane == nil || lane.identity != identity {
		done := lanes.draining[identity]
		lanes.mu.Unlock()
		if done != nil {
			<-done
		}
		return false
	}
	// Even when lane.closing is already set (by lanes.run or markSelectedClosing),
	// drive teardown and join lane.done so callers never observe an in-flight
	// transport Close still holding physical sockets after DetachLane returns.
	alreadyClosing := lane.closing
	lanes.detachAndUnlock(lane)
	return !alreadyClosing
}

// Remove this exact epoch before dropping the registry lock. Transport teardown
// can re-enter the runtime or wait for the pump to finish retiring the lane.
func (lanes *runtimeLanes) detachAndUnlock(lane *RuntimeLane) {
	lane.closing = true
	delete(lanes.active, lane.identity.ID)
	lanes.draining[lane.identity] = lane.done
	cancel, channel := lane.cancel, lane.channel
	lanes.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	lane.closeChannelReference(channel)
	if lane.started {
		<-lane.done
	} else {
		lanes.completeLane(lane)
	}
}

func (lanes *runtimeLanes) len() int {
	lanes.mu.Lock()
	defer lanes.mu.Unlock()
	return len(lanes.active)
}

func (lanes *runtimeLanes) acceptTerminal() error {
	lanes.terminalMu.Lock()
	defer lanes.terminalMu.Unlock()
	if lanes.terminalAdmitted {
		return nil
	}
	if lanes.runtime.role != protocolsession.RoleSender {
		return protocolsession.ErrInvalidDirection
	}
	if err := lanes.runtime.operations.TerminateLocal(); err != nil {
		return err
	}
	lanes.terminalAdmitted = true
	return nil
}

func (lanes *runtimeLanes) snapshot() []selectedLane {
	lanes.mu.Lock()
	defer lanes.mu.Unlock()
	return lanes.snapshotLocked()
}

// beginTerminalFanout atomically snapshots every usable lane and seals
// non-initial lane admission so a concurrent replacement cannot attach without
// receiving SessionTerminal or serve as an uncovered successor.
func (lanes *runtimeLanes) beginTerminalFanout() []selectedLane {
	lanes.mu.Lock()
	defer lanes.mu.Unlock()
	result := lanes.snapshotLocked()
	if len(result) > 0 && lanes.runtime != nil && lanes.runtime.role == protocolsession.RoleSender {
		lanes.terminalFanout = true
	}
	return result
}

func (lanes *runtimeLanes) snapshotLocked() []selectedLane {
	result := make([]selectedLane, 0, len(lanes.active))
	for _, id := range lanes.logicalOrder {
		lane := lanes.active[id]
		if lane.usableLocked() {
			result = append(result, lane.selected())
		}
	}
	return result
}

func (lanes *runtimeLanes) shutdown() {
	type ownedLane struct {
		lane    *RuntimeLane
		cancel  context.CancelFunc
		channel protocolsession.FrameChannel
	}
	lanes.mu.Lock()
	lanes.stopping = true
	active := make([]ownedLane, 0, len(lanes.active))
	for _, lane := range lanes.active {
		lane.closing = true
		if lane.started {
			lanes.draining[lane.identity] = lane.done
		}
		active = append(active, ownedLane{lane: lane, cancel: lane.cancel, channel: lane.channel})
	}
	lanes.active = make(map[uint32]*RuntimeLane)
	lanes.mu.Unlock()
	for _, owned := range active {
		if owned.cancel != nil {
			owned.cancel()
		}
		owned.lane.closeChannelReference(owned.channel)
	}
	lanes.wait.Wait()
	for _, owned := range active {
		owned.lane.releaseRuntimeReferences()
	}
	lanes.mu.Lock()
	clear(lanes.draining)
	lanes.mu.Unlock()
}

func (lanes *runtimeLanes) abort() {
	lanes.mu.Lock()
	lanes.stopping = true
	active := make([]*RuntimeLane, 0, len(lanes.active))
	for _, lane := range lanes.active {
		active = append(active, lane)
	}
	lanes.active = make(map[uint32]*RuntimeLane)
	clear(lanes.draining)
	lanes.mu.Unlock()
	for _, lane := range active {
		lane.closeChannel()
		lane.releaseRuntimeReferences()
	}
}
