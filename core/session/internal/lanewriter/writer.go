// Package lanewriter serializes AEAD sealing and FrameChannel delivery for a
// single session lane with priority scheduling and bounded burst fairness.
package lanewriter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type writerState uint8

const (
	writerAccepting writerState = iota
	writerTerminalAccepted
	writerStopped
)

// DeliveryError tags errors produced while sealing or writing on a specific
// lane so retry logic can distinguish per-lane delivery faults from message
// validation errors or session-wide terminal preemption.
type DeliveryError struct {
	err error
}

func (e *DeliveryError) Error() string { return e.err.Error() }
func (e *DeliveryError) Unwrap() error { return e.err }

// EnvelopeSealer seals encoded session messages into wire envelopes in
// monotonic sequence order for a single lane. Implementations that also provide
// SealMessage(protocolsession.Message) take the copy-free path, sealing the
// message's owned plaintext directly instead of an EncodeMessage clone.
type EnvelopeSealer interface {
	Seal(plaintext []byte) (protocolsession.SealedEnvelope, error)
}

type messageSealer interface {
	SealMessage(message protocolsession.Message) (protocolsession.SealedEnvelope, error)
}

// TerminalSend tracks an admitted session terminal frame until delivery settles
// or the caller's wait context expires.
type TerminalSend struct {
	entry *writeEntry
}

// TerminalSendResult records physical delivery evidence for an admitted
// terminal frame.
type TerminalSendResult struct {
	Settled     bool
	Disposition framechannel.SendDisposition
	Err         error
}

// Await blocks until the terminal frame settles or ctx expires.
func (t *TerminalSend) Await(ctx context.Context) TerminalSendResult {
	if t == nil || t.entry == nil {
		return TerminalSendResult{
			Settled: true,
			Err:     protocolsession.MarkNotSent(protocolsession.ErrWriterStopped),
		}
	}
	select {
	case <-t.entry.done:
		return TerminalSendResult{
			Settled:     true,
			Disposition: t.entry.disposition,
			Err:         t.entry.err,
		}
	default:
	}
	select {
	case <-t.entry.done:
		return TerminalSendResult{
			Settled:     true,
			Disposition: t.entry.disposition,
			Err:         t.entry.err,
		}
	case <-ctx.Done():
		return TerminalSendResult{Settled: false, Err: ctx.Err()}
	}
}

// Writer serializes AEAD sealing and FrameChannel writes for one lane with
// strict priority (terminal > urgent control > normal control > background
// control > data) and bounded burst fairness.
// Physical sends always execute on the lane's lifetime context so caller
// cancellation can withdraw queued frames cleanly without ever aborting an
// already-sealed AEAD sequence number.
type Writer struct {
	channel        protocolsession.FrameChannel
	controlChannel framechannel.ControlSender
	sealer         EnvelopeSealer
	wake           chan struct{}
	done           chan struct{}
	started        atomic.Bool

	mu     sync.Mutex
	state  writerState
	runErr error
	queue  writeQueue
}

// New constructs a lane writer bound to a single FrameChannel and sealer.
func New(
	channel protocolsession.FrameChannel,
	sealer EnvelopeSealer,
) (*Writer, error) {
	if channel == nil || sealer == nil {
		return nil, protocolsession.ErrNilRuntimeDependency
	}
	controlChannel, _ := framechannel.Resolve[framechannel.ControlSender](channel)
	return &Writer{
		channel:        channel,
		controlChannel: controlChannel,
		sealer:         sealer,
		wake:           make(chan struct{}, 1),
		done:           make(chan struct{}),
	}, nil
}

// Done closes once Run finishes draining queued entries and stops the writer.
func (w *Writer) Done() <-chan struct{} { return w.done }

// Accepting reports whether the writer still admits non-terminal frames.
func (w *Writer) Accepting() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state == writerAccepting
}

// Active reports whether the writer has not yet stopped, covering both normal
// acceptance and in-flight delivery of an already-admitted terminal frame.
func (w *Writer) Active() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state != writerStopped
}

// DeliveringTerminal reports whether the writer has admitted a terminal frame
// and has not yet stopped.
func (w *Writer) DeliveringTerminal() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state == writerTerminalAccepted
}

// SendControl enqueues a non-data, non-terminal control frame and waits until
// it settles or ctx cancels.
func (w *Writer) SendControl(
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

// SendData enqueues a data frame and waits until it settles or ctx cancels.
func (w *Writer) SendData(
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
func (w *Writer) EnqueueControl(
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

// EnqueueTerminal preempts all queued control/data frames on this lane.
func (w *Writer) EnqueueTerminal(
	message protocolsession.Message,
	onAccept func() error,
) (*TerminalSend, error) {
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
	terminalErr := protocolsession.MarkNotSent(protocolsession.ErrWriterTerminal)
	callbacks := w.queue.preemptForTerminal(entry, terminalErr)
	w.mu.Unlock()
	for _, fn := range callbacks {
		fn(false)
	}
	w.signal()
	return &TerminalSend{entry: entry}, nil
}

// Run executes the single-goroutine seal-and-send loop on ctx until ctx
// cancels, a delivery fails, or a terminal frame completes.
func (w *Writer) Run(ctx context.Context) error {
	if !w.started.CompareAndSwap(false, true) {
		return protocolsession.ErrWriterStopped
	}
	err := w.runLoop(ctx)
	w.stop(err)
	return err
}

func (w *Writer) send(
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

func (w *Writer) enqueue(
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
	if err := w.queue.admit(entry); err != nil {
		w.mu.Unlock()
		return nil, err
	}
	w.mu.Unlock()
	w.signal()
	return entry, nil
}

func (w *Writer) cancelQueuedOrLeaveInFlight(entry *writeEntry, cause error) error {
	w.mu.Lock()
	switch entry.phase {
	case writeDone:
		err := entry.err
		w.mu.Unlock()
		return err
	case writeQueued:
		w.queue.withdraw(entry)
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

func (w *Writer) runLoop(ctx context.Context) error {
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

func (w *Writer) popNext() *writeEntry {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.queue.popNext()
}

func (w *Writer) deliver(ctx context.Context, entry *writeEntry) error {
	var (
		sealed protocolsession.SealedEnvelope
		err    error
	)
	if direct, ok := w.sealer.(messageSealer); ok {
		sealed, err = direct.SealMessage(entry.message)
	} else {
		var plaintext []byte
		plaintext, err = protocolsession.EncodeMessage(entry.message)
		if err == nil {
			sealed, err = w.sealer.Seal(plaintext)
		}
	}
	if err != nil {
		wrapped := protocolsession.MarkNotSent(&DeliveryError{err: fmt.Errorf("write message kind %d: %w", entry.kind, err)})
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
	var wrapped error = &DeliveryError{err: fmt.Errorf("write message kind %d: %w", entry.kind, sendErr)}
	if disposition != framechannel.SendAccepted {
		wrapped = protocolsession.MarkNotSent(wrapped)
	}
	w.finishEntry(entry, disposition, wrapped)
	return wrapped
}

func (w *Writer) finishEntry(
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

func (w *Writer) sendFrame(
	ctx context.Context,
	class writeClass,
	frame framechannel.Frame,
) error {
	if class == writeClassTerminal {
		return w.channel.SendTerminal(ctx, frame)
	}
	if class == writeClassControl && w.controlChannel != nil {
		return w.controlChannel.SendControl(ctx, frame)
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

func (w *Writer) stop(runErr error) {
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
	callbacks := w.queue.drainAll(notSentCause)
	close(w.done)
	w.mu.Unlock()
	for _, fn := range callbacks {
		fn(false)
	}
}

func (w *Writer) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}
