package sessioncore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type writeClass uint8

const (
	writeClassControl writeClass = iota
	writeClassData
	writeClassTerminal
)

type controlPriority uint8

const (
	controlPriorityUrgent controlPriority = iota
	controlPriorityNormal
	controlPriorityBackground
	controlPriorityCount
)

// Urgent headroom is reserved for small lane-admission and path/TURN controls
// so an already-open P2P lane can attach without queuing behind regular traffic.
// peer_offer and peer_answer stay in normal behind lane_attach (larger SDP
// payloads initiating a speculative attempt) while remaining ahead of trickle
// peer_candidate bursts and shielded by hasPendingPeerHandshake.
func classifyControlPriority(kind protocolsession.MessageKind) controlPriority {
	switch kind {
	case protocolsession.MessageLaneAttach,
		protocolsession.MessagePeerPathControl,
		protocolsession.MessageTURNControl:
		return controlPriorityUrgent
	case protocolsession.MessagePeerCandidate:
		return controlPriorityBackground
	default:
		return controlPriorityNormal
	}
}

type writePhase uint8

const (
	writeQueued writePhase = iota
	writeInFlight
	writeDone
)

type writeEntry struct {
	class       writeClass
	kind        protocolsession.MessageKind
	plaintext   []byte
	frameSize   int
	onDone      func(deliveredOrUncertain bool)
	done        chan struct{}
	phase       writePhase
	disposition framechannel.SendDisposition
	err         error
}

type writerState uint8

const (
	writerAccepting writerState = iota
	writerTerminalAccepted
	writerStopped
)

type laneQueueUsage struct {
	frames int
	bytes  int
}

// laneDeliveryError tags errors produced while sealing or writing on a specific
// lane so retry logic can distinguish per-lane delivery faults from message
// validation errors or session-wide terminal preemption.
type laneDeliveryError struct {
	err error
}

func (e *laneDeliveryError) Error() string { return e.err.Error() }
func (e *laneDeliveryError) Unwrap() error { return e.err }

type envelopeSealer interface {
	Seal(plaintext []byte) (protocolsession.SealedEnvelope, error)
}

// laneWriter serializes AEAD sealing and FrameChannel writes for one lane with
// strict priority (terminal > urgent control > normal control > background
// control > data) and bounded burst fairness.
// Physical sends always execute on the lane's lifetime context so caller
// cancellation can withdraw queued frames cleanly without ever aborting an
// already-sealed AEAD sequence number.
type laneWriter struct {
	channel protocolsession.FrameChannel
	sealer  envelopeSealer
	wake    chan struct{}
	done    chan struct{}
	started atomic.Bool

	mu                 sync.Mutex
	state              writerState
	runErr             error
	terminal           *writeEntry
	control            [controlPriorityCount][]*writeEntry
	data               []*writeEntry
	controlUsage       [controlPriorityCount]laneQueueUsage
	dataUsage          laneQueueUsage
	controlBurst       int
	urgentControlBurst int
	normalControlBurst int
}

func newLaneWriter(
	channel protocolsession.FrameChannel,
	sealer envelopeSealer,
) (*laneWriter, error) {
	if channel == nil || sealer == nil {
		return nil, protocolsession.ErrNilRuntimeDependency
	}
	return &laneWriter{
		channel: channel,
		sealer:  sealer,
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
	}, nil
}

func (w *laneWriter) Done() <-chan struct{} { return w.done }

func (w *laneWriter) Accepting() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state == writerAccepting
}

// Active reports whether the writer has not yet stopped, covering both normal
// acceptance and in-flight delivery of an already-admitted terminal frame.
func (w *laneWriter) Active() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state != writerStopped
}

// DeliveringTerminal reports whether the writer has admitted a terminal frame
// and has not yet stopped.
func (w *laneWriter) DeliveringTerminal() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state == writerTerminalAccepted
}

func (w *laneWriter) SendControl(
	ctx context.Context,
	message protocolsession.Message,
	onDone func(deliveredOrUncertain bool),
) error {
	if message.IsData() || message.Kind() == protocolsession.MessageSessionTerminal {
		if onDone != nil {
			onDone(false)
		}
		return protocolsession.MarkNotSent(protocolsession.ErrMessageClass)
	}
	return w.send(ctx, writeClassControl, message, onDone)
}

func (w *laneWriter) SendData(
	ctx context.Context,
	message protocolsession.Message,
	onDone func(deliveredOrUncertain bool),
) error {
	if !message.IsData() {
		if onDone != nil {
			onDone(false)
		}
		return protocolsession.MarkNotSent(protocolsession.ErrMessageClass)
	}
	return w.send(ctx, writeClassData, message, onDone)
}

// EnqueueControl queues a control message without waiting for physical delivery
// (used for best-effort CANCEL and offer replay ahead of a migrated candidate).
func (w *laneWriter) EnqueueControl(
	message protocolsession.Message,
	onDone func(deliveredOrUncertain bool),
) error {
	if message.IsData() || message.Kind() == protocolsession.MessageSessionTerminal {
		if onDone != nil {
			onDone(false)
		}
		return protocolsession.MarkNotSent(protocolsession.ErrMessageClass)
	}
	_, err := w.enqueue(writeClassControl, message, onDone)
	if err != nil && onDone != nil {
		onDone(false)
	}
	return err
}

type terminalSend struct {
	entry *writeEntry
}

type terminalSendResult struct {
	settled     bool
	disposition framechannel.SendDisposition
	err         error
}

func (t *terminalSend) Await(ctx context.Context) terminalSendResult {
	if t == nil || t.entry == nil {
		return terminalSendResult{settled: true, err: protocolsession.MarkNotSent(protocolsession.ErrWriterStopped)}
	}
	select {
	case <-t.entry.done:
		return terminalSendResult{settled: true, disposition: t.entry.disposition, err: t.entry.err}
	default:
	}
	select {
	case <-t.entry.done:
		return terminalSendResult{settled: true, disposition: t.entry.disposition, err: t.entry.err}
	case <-ctx.Done():
		return terminalSendResult{settled: false, err: ctx.Err()}
	}
}

// EnqueueTerminal preempts all queued control/data frames on this lane.
func (w *laneWriter) EnqueueTerminal(
	message protocolsession.Message,
	onAccept func() error,
) (*terminalSend, error) {
	if message.Kind() != protocolsession.MessageSessionTerminal {
		return nil, protocolsession.MarkNotSent(protocolsession.ErrMessageClass)
	}
	entry, err := prepareWriteEntry(writeClassTerminal, message, nil)
	if err != nil {
		return nil, protocolsession.MarkNotSent(err)
	}
	w.mu.Lock()
	if w.state == writerTerminalAccepted {
		w.mu.Unlock()
		return nil, protocolsession.MarkNotSent(protocolsession.ErrWriterTerminal)
	}
	if w.state == writerStopped {
		w.mu.Unlock()
		return nil, protocolsession.MarkNotSent(protocolsession.ErrWriterStopped)
	}
	if onAccept != nil {
		if err := onAccept(); err != nil {
			w.mu.Unlock()
			return nil, protocolsession.MarkNotSent(err)
		}
	}
	w.state = writerTerminalAccepted
	drainedControl := w.control
	drainedData := w.data
	w.control = [controlPriorityCount][]*writeEntry{}
	w.data = nil
	w.controlUsage = [controlPriorityCount]laneQueueUsage{}
	w.dataUsage = laneQueueUsage{}
	w.controlBurst = 0
	w.urgentControlBurst = 0
	w.normalControlBurst = 0
	w.terminal = entry
	terminalErr := protocolsession.MarkNotSent(protocolsession.ErrWriterTerminal)
	callbacks := make([]func(bool), 0, countControlEntries(drainedControl)+len(drainedData))
	callbacks = finishControlEntriesLocked(callbacks, drainedControl, 0, terminalErr)
	callbacks = finishEntriesLocked(callbacks, drainedData, 0, terminalErr)
	w.mu.Unlock()
	for _, fn := range callbacks {
		fn(false)
	}
	w.signal()
	return &terminalSend{entry: entry}, nil
}

func (w *laneWriter) send(
	ctx context.Context,
	class writeClass,
	message protocolsession.Message,
	onDone func(deliveredOrUncertain bool),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		if onDone != nil {
			onDone(false)
		}
		return protocolsession.MarkNotSent(err)
	}
	entry, err := w.enqueue(class, message, onDone)
	if err != nil {
		if onDone != nil {
			onDone(false)
		}
		return err
	}
	select {
	case <-entry.done:
		return entry.err
	case <-ctx.Done():
		return w.cancelQueuedOrLeaveInFlight(entry, ctx.Err())
	}
}

func (w *laneWriter) enqueue(
	class writeClass,
	message protocolsession.Message,
	onDone func(deliveredOrUncertain bool),
) (*writeEntry, error) {
	entry, err := prepareWriteEntry(class, message, onDone)
	if err != nil {
		return nil, protocolsession.MarkNotSent(err)
	}
	w.mu.Lock()
	if w.state == writerTerminalAccepted {
		w.mu.Unlock()
		return nil, protocolsession.MarkNotSent(protocolsession.ErrWriterTerminal)
	}
	if w.state == writerStopped {
		w.mu.Unlock()
		return nil, protocolsession.MarkNotSent(protocolsession.ErrWriterStopped)
	}
	if class == writeClassData {
		if w.dataUsage.frames >= protocolsession.DataQueueFrameLimit ||
			entry.frameSize > protocolsession.DataQueueByteLimit-w.dataUsage.bytes {
			w.mu.Unlock()
			return nil, protocolsession.MarkNotSent(protocolsession.ErrDataQueueFull)
		}
		w.dataUsage.frames++
		w.dataUsage.bytes += entry.frameSize
		w.data = append(w.data, entry)
	} else {
		tier := classifyControlPriority(entry.kind)
		if !w.canAdmitControlLocked(tier, entry.frameSize) {
			w.mu.Unlock()
			return nil, protocolsession.MarkNotSent(protocolsession.ErrControlQueueFull)
		}
		w.controlUsage[tier].frames++
		w.controlUsage[tier].bytes += entry.frameSize
		w.control[tier] = append(w.control[tier], entry)
	}
	w.mu.Unlock()
	w.signal()
	return entry, nil
}

func (w *laneWriter) cancelQueuedOrLeaveInFlight(entry *writeEntry, cause error) error {
	w.mu.Lock()
	switch entry.phase {
	case writeDone:
		err := entry.err
		w.mu.Unlock()
		return err
	case writeQueued:
		if entry.class == writeClassData {
			w.data = removeWriteEntry(w.data, entry)
			w.dataUsage.frames--
			w.dataUsage.bytes -= entry.frameSize
			if len(w.data) == 0 {
				w.controlBurst = 0
				w.urgentControlBurst = 0
			}
		} else {
			tier := classifyControlPriority(entry.kind)
			w.control[tier] = removeWriteEntry(w.control[tier], entry)
			w.controlUsage[tier].frames--
			w.controlUsage[tier].bytes -= entry.frameSize
			if tier == controlPriorityBackground && len(w.control[controlPriorityBackground]) == 0 {
				w.normalControlBurst = 0
			}
		}
		notSentErr := protocolsession.MarkNotSent(cause)
		onDone := finishEntryLocked(entry, 0, notSentErr)
		w.mu.Unlock()
		if onDone != nil {
			onDone(false)
		}
		return notSentErr
	default:
		// Already in flight on laneCtx: let the physical send finish so AEAD
		// sequence monotonicity is preserved; caller cannot prove non-delivery.
		w.mu.Unlock()
		return cause
	}
}

func (w *laneWriter) Run(ctx context.Context) error {
	if !w.started.CompareAndSwap(false, true) {
		return protocolsession.ErrWriterStopped
	}
	err := w.runLoop(ctx)
	w.stop(err)
	return err
}

func (w *laneWriter) runLoop(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := w.popNext()
		if entry == nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-w.wake:
				continue
			}
		}
		err := w.deliver(ctx, entry)
		if err != nil || entry.class == writeClassTerminal {
			return err
		}
	}
}

func (w *laneWriter) popNext() *writeEntry {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.terminal != nil {
		entry := w.terminal
		w.terminal = nil
		entry.phase = writeInFlight
		return entry
	}
	// Urgent controls bypass lower-tier controlBurst accounting and never wait
	// behind multi-frame data bursts, yielding a single data frame only after
	// their own full burst while data is queued.
	if len(w.control[controlPriorityUrgent]) > 0 {
		if w.urgentControlBurst >= protocolsession.MaximumControlBurst {
			if entry := w.popDataLocked(); entry != nil {
				return entry
			}
		}
		return w.popControlTierLocked(controlPriorityUrgent)
	}
	if w.controlBurst >= protocolsession.MaximumControlBurst {
		if entry := w.popDataLocked(); entry != nil {
			return entry
		}
	}
	// Bound consecutive normal control frames when trickle ICE candidates wait
	// so heavy block-request traffic cannot starve P2P recovery, while never
	// letting a candidate overtake a queued peer_offer or peer_answer.
	if w.normalControlBurst >= protocolsession.MaximumControlBurst &&
		len(w.control[controlPriorityBackground]) > 0 &&
		!hasPendingPeerHandshake(w.control[controlPriorityNormal]) {
		return w.popControlTierLocked(controlPriorityBackground)
	}
	if entry := w.popControlTierLocked(controlPriorityNormal); entry != nil {
		return entry
	}
	w.normalControlBurst = 0
	if entry := w.popControlTierLocked(controlPriorityBackground); entry != nil {
		return entry
	}
	return w.popDataLocked()
}

func (w *laneWriter) popControlTierLocked(tier controlPriority) *writeEntry {
	entry, queue := shiftWriteEntry(w.control[tier])
	if entry == nil {
		return nil
	}
	w.control[tier] = queue
	w.controlUsage[tier].frames--
	w.controlUsage[tier].bytes -= entry.frameSize
	// Only accumulate fairness debt while the lower-priority queue is actually
	// waiting so idle history never penalizes future controls.
	if len(w.data) > 0 {
		w.controlBurst++
		if tier == controlPriorityUrgent {
			w.urgentControlBurst++
		}
	} else {
		w.controlBurst = 0
		w.urgentControlBurst = 0
	}
	switch tier {
	case controlPriorityNormal:
		if len(w.control[controlPriorityBackground]) > 0 {
			w.normalControlBurst++
		} else {
			w.normalControlBurst = 0
		}
	case controlPriorityBackground:
		w.normalControlBurst = 0
	}
	entry.phase = writeInFlight
	return entry
}

func (w *laneWriter) popDataLocked() *writeEntry {
	entry, queue := shiftWriteEntry(w.data)
	if entry == nil {
		return nil
	}
	w.data = queue
	w.dataUsage.frames--
	w.dataUsage.bytes -= entry.frameSize
	w.controlBurst = 0
	w.urgentControlBurst = 0
	entry.phase = writeInFlight
	return entry
}

func shiftWriteEntry(queue []*writeEntry) (*writeEntry, []*writeEntry) {
	if len(queue) == 0 {
		return nil, nil
	}
	entry := queue[0]
	queue[0] = nil
	queue = queue[1:]
	if len(queue) == 0 {
		queue = nil
	}
	return entry, queue
}

func (w *laneWriter) deliver(ctx context.Context, entry *writeEntry) error {
	sealed, err := w.sealer.Seal(entry.plaintext)
	if err != nil {
		wrapped := protocolsession.MarkNotSent(&laneDeliveryError{err: fmt.Errorf("write message kind %d: %w", entry.kind, err)})
		w.finishEntry(entry, 0, wrapped)
		return wrapped
	}
	sendErr := w.sendFrame(ctx, entry.class, framechannel.Frame(sealed.Frame))
	disposition := framechannel.SendDispositionOf(sendErr)
	if sendErr == nil {
		w.finishEntry(entry, framechannel.SendAccepted, nil)
		return nil
	}
	// Non-terminal sends interrupted purely by lane-context cancellation reflect
	// writer shutdown rather than a transport or caller-context failure.
	if entry.class != writeClassTerminal && isPureLaneContextCancellation(ctx.Err(), sendErr) {
		stoppedErr := protocolsession.ErrWriterStopped
		if disposition != framechannel.SendAccepted {
			stoppedErr = protocolsession.MarkNotSent(stoppedErr)
		}
		w.finishEntry(entry, disposition, stoppedErr)
		return ctx.Err()
	}
	var wrapped error = &laneDeliveryError{err: fmt.Errorf("write message kind %d: %w", entry.kind, sendErr)}
	if disposition != framechannel.SendAccepted {
		wrapped = protocolsession.MarkNotSent(wrapped)
	}
	w.finishEntry(entry, disposition, wrapped)
	return wrapped
}

func (w *laneWriter) finishEntry(
	entry *writeEntry,
	disposition framechannel.SendDisposition,
	err error,
) {
	w.mu.Lock()
	onDone := finishEntryLocked(entry, disposition, err)
	w.mu.Unlock()
	if onDone != nil {
		onDone(err == nil || !protocolsession.IsNotSent(err))
	}
}

func (w *laneWriter) sendFrame(
	ctx context.Context,
	class writeClass,
	frame framechannel.Frame,
) error {
	if class == writeClassTerminal {
		return w.channel.SendTerminal(ctx, frame)
	}
	if class == writeClassControl {
		if controlChannel, ok := w.channel.(interface {
			SendControl(context.Context, framechannel.Frame) error
		}); ok {
			return controlChannel.SendControl(ctx, frame)
		}
	}
	return w.channel.Send(ctx, frame)
}

func isPureLaneContextCancellation(ctxErr, sendErr error) bool {
	if ctxErr != context.Canceled || sendErr == nil { //nolint:errorlint // Match only bare lane-ctx cancellation.
		return false
	}
	if sendErr == context.Canceled { //nolint:errorlint // Match only bare lane-ctx cancellation.
		return true
	}
	if errors.Is(sendErr, framechannel.ErrSendRejected) || errors.Is(sendErr, framechannel.ErrSendRetired) {
		return errors.Unwrap(sendErr) == context.Canceled //nolint:errorlint // Only unwrap framechannel disposition around bare lane-ctx cancellation.
	}
	return false
}

func (w *laneWriter) stop(runErr error) {
	cause := protocolsession.ErrWriterStopped
	// Lane-context cancellation stops the writer normally; omit bare
	// context.Canceled so drained queued sends are not misattributed to caller
	// cancellation, while retaining real transport delivery failures.
	if runErr != nil && runErr != context.Canceled { //nolint:errorlint // Match only bare lane-ctx cancellation.
		cause = errors.Join(protocolsession.ErrWriterStopped, runErr)
	}
	notSentCause := protocolsession.MarkNotSent(cause)

	w.mu.Lock()
	w.state = writerStopped
	w.runErr = runErr
	drainedControl := w.control
	drainedData := w.data
	drainedTerminal := w.terminal
	w.control = [controlPriorityCount][]*writeEntry{}
	w.data = nil
	w.terminal = nil
	w.controlUsage = [controlPriorityCount]laneQueueUsage{}
	w.dataUsage = laneQueueUsage{}
	w.controlBurst = 0
	w.urgentControlBurst = 0
	w.normalControlBurst = 0
	callbacks := make([]func(bool), 0, countControlEntries(drainedControl)+len(drainedData)+1)
	callbacks = finishControlEntriesLocked(callbacks, drainedControl, 0, notSentCause)
	callbacks = finishEntriesLocked(callbacks, drainedData, 0, notSentCause)
	if drainedTerminal != nil {
		if fn := finishEntryLocked(drainedTerminal, 0, notSentCause); fn != nil {
			callbacks = append(callbacks, fn)
		}
	}
	close(w.done)
	w.mu.Unlock()
	for _, fn := range callbacks {
		fn(false)
	}
}

func (w *laneWriter) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func finishEntryLocked(
	entry *writeEntry,
	disposition framechannel.SendDisposition,
	err error,
) func(bool) {
	if entry.phase == writeDone {
		return nil
	}
	entry.phase = writeDone
	entry.disposition = disposition
	entry.err = err
	onDone := entry.onDone
	entry.onDone = nil
	close(entry.done)
	return onDone
}

func finishEntriesLocked(
	callbacks []func(bool),
	entries []*writeEntry,
	disposition framechannel.SendDisposition,
	err error,
) []func(bool) {
	for _, entry := range entries {
		if fn := finishEntryLocked(entry, disposition, err); fn != nil {
			callbacks = append(callbacks, fn)
		}
	}
	return callbacks
}

func prepareWriteEntry(
	class writeClass,
	message protocolsession.Message,
	onDone func(deliveredOrUncertain bool),
) (*writeEntry, error) {
	plaintext, err := protocolsession.EncodeMessage(message)
	if err != nil {
		return nil, err
	}
	frameSize, err := protocolsession.EnvelopeFrameSize(len(plaintext))
	if err != nil {
		return nil, err
	}
	return &writeEntry{
		class:     class,
		kind:      message.Kind(),
		plaintext: plaintext,
		frameSize: frameSize,
		onDone:    onDone,
		done:      make(chan struct{}),
		phase:     writeQueued,
	}, nil
}

func hasPendingPeerHandshake(queue []*writeEntry) bool {
	for _, entry := range queue {
		if entry.kind == protocolsession.MessagePeerOffer || entry.kind == protocolsession.MessagePeerAnswer {
			return true
		}
	}
	return false
}

func (w *laneWriter) canAdmitControlLocked(tier controlPriority, frameSize int) bool {
	// Urgent controls own dedicated headroom so regular/background congestion
	// can never reject lane admission or path maintenance. Background controls
	// stay sub-capped within the regular pool so trickle candidates cannot fill
	// all normal request/response slots.
	if tier == controlPriorityUrgent {
		urgent := w.controlUsage[controlPriorityUrgent]
		return urgent.frames < protocolsession.UrgentControlQueueFrameLimit &&
			frameSize <= protocolsession.UrgentControlQueueByteLimit-urgent.bytes
	}
	background := w.controlUsage[controlPriorityBackground]
	if tier == controlPriorityBackground &&
		(background.frames >= protocolsession.BackgroundControlQueueFrameLimit ||
			frameSize > protocolsession.BackgroundControlQueueByteLimit-background.bytes) {
		return false
	}
	normal := w.controlUsage[controlPriorityNormal]
	return normal.frames+background.frames < protocolsession.RegularControlQueueFrameLimit &&
		frameSize <= protocolsession.RegularControlQueueByteLimit-(normal.bytes+background.bytes)
}

func (w *laneWriter) queuedControlFramesLocked() int {
	total := 0
	for _, usage := range w.controlUsage {
		total += usage.frames
	}
	return total
}

func countControlEntries(queues [controlPriorityCount][]*writeEntry) int {
	total := 0
	for _, queue := range queues {
		total += len(queue)
	}
	return total
}

func finishControlEntriesLocked(
	callbacks []func(bool),
	queues [controlPriorityCount][]*writeEntry,
	disposition framechannel.SendDisposition,
	err error,
) []func(bool) {
	for _, queue := range queues {
		callbacks = finishEntriesLocked(callbacks, queue, disposition, err)
	}
	return callbacks
}

func removeWriteEntry(queue []*writeEntry, target *writeEntry) []*writeEntry {
	for i, entry := range queue {
		if entry == target {
			copy(queue[i:], queue[i+1:])
			queue[len(queue)-1] = nil
			queue = queue[:len(queue)-1]
			if len(queue) == 0 {
				return nil
			}
			return queue
		}
	}
	return queue
}
