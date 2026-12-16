package receive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/revisionwait"
	"github.com/windshare/windshare/engine/internal/preview"
)

const (
	previewStreamChunkBytes uint64 = 1 << 20
	previewReleaseTimeout          = 2 * time.Second
	maxPreviewReopenRetries        = 1
	previewCapacityBudget          = 2 * time.Second
)

type previewRevisionReader interface {
	transfer.RevisionClient
	transfer.RangeReader
	transfer.SessionIdentity
	WaitSessionChange(context.Context, protocolsession.ProtocolSessionID) (protocolsession.ProtocolSessionID, error)
	PrioritizeRevisionRetry(context.Context, protocolsession.ProtocolSessionID) <-chan revisionwait.ReleaseOutcome
}

type previewSource struct {
	reader      previewRevisionReader
	observe     func(context.Context)
	diagnostics diagnostics.Sink
}

type FilePreviewKind string

const (
	FilePreviewImage FilePreviewKind = "image"
	FilePreviewText  FilePreviewKind = "text"
)

type FilePreviewMode string

const (
	FilePreviewManual    FilePreviewMode = "manual"
	FilePreviewAutoPhoto FilePreviewMode = "auto"
)

type FilePreviewRequest struct {
	FileID       catalog.FileID
	ExpectedSize *uint64
	Mode         FilePreviewMode
	AllowText    bool
}

type FilePreviewMeta struct {
	Kind        FilePreviewKind
	MIMEType    string
	FileSize    uint64
	PayloadSize uint64
	Width       uint32
	Height      uint32
	Truncated   bool
}

var (
	ErrPreviewUnsupported     = preview.ErrUnsupportedFormat
	ErrPreviewTooLarge        = preview.ErrTooLarge
	ErrPreviewRevisionChanged = preview.ErrRevisionChanged
	ErrPreviewAutoDeferred    = preview.ErrAutoDeferred
	ErrPreviewCorrupt         = preview.ErrCorrupt
)

// StreamFilePreview opens a bounded preview of one remote file on this session,
// validates untrusted image/GIF/text headers before calling onReady, streams the
// verified bytes to the returned writer, and always releases both the remote
// revision handle and session content lease before returning.
func (s *Session) StreamFilePreview(
	ctx context.Context,
	request FilePreviewRequest,
	onReady func(FilePreviewMeta) (io.Writer, error),
) error {
	if ctx == nil || request.FileID.IsZero() || onReady == nil {
		return errInvalidRequest
	}
	mode := request.Mode
	if mode == "" {
		mode = FilePreviewManual
	}
	if mode != FilePreviewManual && mode != FilePreviewAutoPhoto {
		return errInvalidRequest
	}

	lease, err := s.AcquireContent(ctx, nil)
	if err != nil {
		return err
	}
	defer lease.Release()

	opCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopSession := context.AfterFunc(lease.Context(), cancel)
	defer stopSession()

	request.Mode = mode
	source := previewSource{
		reader: lease.Continuation(), diagnostics: s.deps.Control.Diagnostics,
		observe: func(ctx context.Context) { lease.ObserveContent(ctx) },
	}
	return streamFilePreview(opCtx, lease.Context(), source, request, onReady)
}

func streamFilePreview(
	opCtx context.Context,
	releaseBaseCtx context.Context,
	source previewSource,
	request FilePreviewRequest,
	onReady func(FilePreviewMeta) (io.Writer, error),
) error {
	var reopens int
	var retriedCapacity bool
	before := source.reader.ProtocolSessionID()
	opened, err := source.reader.OpenRevision(opCtx, request.FileID)
	for {
		ready := false
		if err == nil {
			err = source.streamOpenedPreview(opCtx, releaseBaseCtx, opened, request, func(meta FilePreviewMeta) (io.Writer, error) {
				ready = true
				return onReady(meta)
			})
		} else {
			err = classifyPreviewError(err)
		}
		// Once headers are sent a restart could splice two different payloads.
		if err == nil || ready || opCtx.Err() != nil {
			return err
		}
		if signal, busy := revisionwait.MatchCapacitySignal(err); busy {
			if retriedCapacity {
				return err
			}
			retriedCapacity = true
			opened, err = source.retryAfterCapacity(opCtx, request, before, signal)
			continue
		}
		// Reopening a matching revision preserves the single-handle header check.
		// A transient quota denial must not spend that separate recovery attempt.
		if reopens >= maxPreviewReopenRetries || !isReusableRevisionReopen(err) {
			return err
		}
		reopens++
		before = source.reader.ProtocolSessionID()
		opened, err = source.reader.OpenRevision(opCtx, request.FileID)
	}
}

func (source previewSource) retryAfterCapacity(
	ctx context.Context, request FilePreviewRequest, before protocolsession.ProtocolSessionID, signal *revisionwait.CapacitySignal,
) (transfer.OpenedRevision, error) {
	current := source.reader.ProtocolSessionID()
	owner := signal.ProtocolSession()
	if owner != before && owner != current {
		return transfer.OpenedRevision{}, signal
	}
	trace := func(decision string) {
		if !source.diagnostics.Enabled() {
			return
		}
		source.diagnostics.Emit(diagnostics.New("receive_preview_capacity", diagnostics.Fields{
			"file_id": diagnostics.Identity(request.FileID.Bytes()), "decision": diagnostics.Text(decision),
			"hint_ms": diagnostics.Millis(signal.RetryAfter()),
		}).Correlate(diagnostics.Fields{
			"protocol_session_id":   diagnostics.Identity(owner[:]),
			"protocol_operation_id": diagnostics.Uint(signal.ProtocolOperation().Uint64()),
		}))
	}
	if request.Mode == FilePreviewAutoPhoto {
		trace("defer")
		return transfer.OpenedRevision{}, ErrPreviewAutoDeferred
	}
	if current != owner && !current.IsZero() {
		trace("session_replaced")
		return source.reader.OpenRevision(ctx, request.FileID)
	}
	// A manual action can tolerate a short wait for a sibling RELEASE. A long
	// hint cannot fit this interactive budget and must never be shortened.
	if signal.RetryAfter() >= previewCapacityBudget {
		trace("budget_exceeded")
		return transfer.OpenedRevision{}, signal
	}
	waiter, err := revisionwait.NewWaiter(revisionwait.Config{
		WaitBudget: previewCapacityBudget, WatchSession: source.reader.WaitSessionChange,
	})
	if err != nil {
		return transfer.OpenedRevision{}, err
	}
	// The turn must expire even if the retry RPC stalls. The OPEN itself and
	// the response body retain the caller's lifetime, not the capacity budget.
	turn, yield := context.WithTimeout(ctx, previewCapacityBudget)
	defer yield()
	release := source.reader.PrioritizeRevisionRetry(turn, owner)
	if release != nil {
		trace("wait_release")
	} else {
		trace("backoff")
	}
	outcome, err := waiter.WaitForRelease(ctx, signal, release, func(event revisionwait.Trace) {
		switch event.Stage {
		case revisionwait.TraceReleaseConfirmed:
			trace("release_confirmed")
		case revisionwait.TraceReleaseUnconfirmed:
			trace("release_unconfirmed")
		case revisionwait.TraceWaitCanceled:
			trace("canceled")
		case revisionwait.TraceSessionEnded:
			trace("session_ended")
		}
	})
	switch outcome {
	case revisionwait.WaitRetry:
		waiter.Stop(nil)
		if source.reader.ProtocolSessionID() != owner {
			yield()
			trace("session_replaced")
		}
		opened, err := source.reader.OpenRevision(ctx, request.FileID)
		if err == nil {
			trace("retry_succeeded")
		} else {
			trace("retry_failed")
		}
		return opened, err
	case revisionwait.WaitBudgetPaused:
		trace("budget_exceeded")
		return transfer.OpenedRevision{}, signal
	default:
		return transfer.OpenedRevision{}, err
	}
}

func (source previewSource) streamOpenedPreview(
	opCtx context.Context,
	releaseBaseCtx context.Context,
	opened transfer.OpenedRevision,
	request FilePreviewRequest,
	onReady func(FilePreviewMeta) (io.Writer, error),
) error {
	mode := request.Mode
	cont := source.reader
	defer func() {
		releaseCtx, releaseCancel := context.WithTimeout(releaseBaseCtx, previewReleaseTimeout)
		defer releaseCancel()
		_ = cont.ReleaseRevision(releaseCtx, opened.Handle)
	}()

	descriptor := opened.Descriptor
	exactSize := descriptor.ExactSize()
	if request.ExpectedSize != nil && *request.ExpectedSize != exactSize {
		return fmt.Errorf("%w: expected %d bytes, remote reports %d", ErrPreviewRevisionChanged, *request.ExpectedSize, exactSize)
	}

	readSpan := func(offset, length uint64) ([]byte, error) {
		data, readErr := readPreviewRange(opCtx, cont, opened.Handle, descriptor, offset, length)
		if readErr != nil {
			return nil, classifyPreviewError(readErr)
		}
		if source.observe != nil {
			source.observe(opCtx)
		}
		return data, nil
	}

	if exactSize == 0 {
		return streamTextPreview(mode, request.AllowText, nil, 0, onReady)
	}

	initialLen := min(exactSize, preview.HeaderWindowBytes)
	initial, err := readSpan(0, initialLen)
	if err != nil {
		return err
	}

	header, isImage, err := preview.SniffImageHeader(initial, exactSize, readSpan)
	if err != nil {
		// Only downgrade content/policy rejections during speculative auto-preview;
		// multi-window readSpan errors (revision drift, cancellation, closed/transport)
		// must keep their runtime semantics just like window 0 and body reads.
		if mode == FilePreviewAutoPhoto && preview.IsContentRejection(err) {
			return fmt.Errorf("%w: %w", ErrPreviewAutoDeferred, err)
		}
		return err
	}
	if isImage {
		return streamImagePreview(mode, header, exactSize, initial, readSpan, onReady)
	}

	if mode == FilePreviewAutoPhoto {
		return fmt.Errorf("%w: file is not a previewable still photo", ErrPreviewAutoDeferred)
	}
	if !request.AllowText {
		return fmt.Errorf("%w: file is not a supported image", ErrPreviewUnsupported)
	}

	prefix := initial
	targetTextLen := min(exactSize, preview.MaxTextBytes)
	if uint64(len(prefix)) < targetTextLen {
		rest, restErr := readSpan(uint64(len(prefix)), targetTextLen-uint64(len(prefix)))
		if restErr != nil {
			return restErr
		}
		combined := make([]byte, len(prefix)+len(rest))
		copy(combined, prefix)
		copy(combined[len(prefix):], rest)
		prefix = combined
	}
	return streamTextPreview(mode, request.AllowText, prefix, exactSize, onReady)
}

func streamImagePreview(
	mode FilePreviewMode,
	header preview.ImageHeader,
	exactSize uint64,
	initial []byte,
	readSpan preview.WindowReader,
	onReady func(FilePreviewMeta) (io.Writer, error),
) error {
	if mode == FilePreviewAutoPhoto {
		if err := preview.RequireAutoPhoto(header, exactSize); err != nil {
			return err
		}
	}

	meta := FilePreviewMeta{
		Kind:        FilePreviewImage,
		MIMEType:    header.MIMEType,
		FileSize:    exactSize,
		PayloadSize: exactSize,
		Width:       header.Width,
		Height:      header.Height,
	}

	// Validate full GIF block framing before advertising HTTP 200 so multi-frame
	// memory bombs are rejected deterministically before GPUI decodes frames.
	if header.MIMEType == "image/gif" {
		return streamGifPreview(header, meta, initial, readSpan, onReady)
	}

	writer, err := onReady(meta)
	if err != nil {
		return err
	}
	if err := writeAll(writer, initial); err != nil {
		return err
	}
	for offset := uint64(len(initial)); offset < exactSize; {
		chunkLen := min(previewStreamChunkBytes, exactSize-offset)
		chunk, readErr := readSpan(offset, chunkLen)
		if readErr != nil {
			return readErr
		}
		if writeErr := writeAll(writer, chunk); writeErr != nil {
			return writeErr
		}
		offset += uint64(len(chunk))
	}
	return nil
}

func streamGifPreview(
	header preview.ImageHeader,
	meta FilePreviewMeta,
	initial []byte,
	readSpan preview.WindowReader,
	onReady func(FilePreviewMeta) (io.Writer, error),
) error {
	full := initial
	if uint64(len(full)) < meta.FileSize {
		rest, err := readSpan(uint64(len(full)), meta.FileSize-uint64(len(full)))
		if err != nil {
			return err
		}
		full = make([]byte, meta.FileSize)
		copy(full, initial)
		copy(full[len(initial):], rest)
	}
	if err := preview.ValidateGifPayload(full, header); err != nil {
		return err
	}
	writer, err := onReady(meta)
	if err != nil {
		return err
	}
	return writeAll(writer, full)
}

func streamTextPreview(
	mode FilePreviewMode,
	allowText bool,
	raw []byte,
	exactSize uint64,
	onReady func(FilePreviewMeta) (io.Writer, error),
) error {
	if mode == FilePreviewAutoPhoto {
		return fmt.Errorf("%w: automatic preview is restricted to still photos", ErrPreviewAutoDeferred)
	}
	if !allowText {
		return fmt.Errorf("%w: text preview not requested", ErrPreviewUnsupported)
	}
	validated, err := preview.ValidateText(raw, exactSize)
	if err != nil {
		return err
	}
	writer, err := onReady(FilePreviewMeta{
		Kind:        FilePreviewText,
		MIMEType:    preview.TextMIMEType,
		FileSize:    exactSize,
		PayloadSize: uint64(len(validated.Bytes)),
		Truncated:   validated.Truncated,
	})
	if err != nil {
		return err
	}
	if len(validated.Bytes) == 0 {
		return nil
	}
	return writeAll(writer, validated.Bytes)
}

func readPreviewRange(
	ctx context.Context,
	cont previewRevisionReader,
	handle transfer.RevisionHandle,
	descriptor content.FileRevisionDescriptor,
	offset, length uint64,
) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	end := offset + length
	if end < offset || end > descriptor.ExactSize() {
		return nil, errInvalidRequest
	}
	sink := &rangeBufferSink{
		base: offset,
		buf:  make([]byte, length),
	}
	if err := cont.ReadRange(ctx, handle, descriptor, content.Range{Offset: offset, End: end}, sink); err != nil {
		return nil, err
	}
	return sink.buf, nil
}

type rangeBufferSink struct {
	mu   sync.Mutex
	base uint64
	buf  []byte
}

func (s *rangeBufferSink) WriteRange(ctx context.Context, offset uint64, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	if offset < s.base {
		return transfer.ErrBlockIdentity
	}
	rel := offset - s.base
	if rel > uint64(len(s.buf)) || uint64(len(data)) > uint64(len(s.buf))-rel {
		return transfer.ErrBlockIdentity
	}
	s.mu.Lock()
	copy(s.buf[rel:rel+uint64(len(data))], data)
	s.mu.Unlock()
	return nil
}

func classifyPreviewError(err error) error {
	if err == nil {
		return nil
	}
	if isPreviewSourceChanged(err) {
		return fmt.Errorf("%w: %w", ErrPreviewRevisionChanged, err)
	}
	return err
}

func isPreviewSourceChanged(err error) bool {
	if reopened, ok := errors.AsType[*content.RevisionReopenedError](err); ok && reopened != nil {
		// Only confirmed metadata/size mismatch proves the source file changed;
		// metadata-agreement and unavailable reopen evidence must stay retryable.
		return reopened.Comparison().Comparison == content.RevisionComparisonMismatch
	}
	if boundary, ok := errors.AsType[*transferfault.BoundaryError](err); ok && boundary != nil {
		return boundary.Fault().SourceChanged()
	}
	if errors.Is(err, transfer.ErrBlockInvalidated) {
		return true
	}
	if value, known := transferfault.ClassifyContent(err); known {
		return value.SourceChanged()
	}
	return false
}

func isReusableRevisionReopen(err error) bool {
	reopened, ok := errors.AsType[*content.RevisionReopenedError](err)
	return ok && reopened != nil && reopened.Comparison().AllowsReuse()
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
