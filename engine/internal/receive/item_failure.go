package receive

import (
	"errors"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
)

// FileFailureKind is the closed consumer-facing classification for a single
// file that did not complete during a receive transfer job.
type FileFailureKind string

const (
	FileFailureUnknown           FileFailureKind = "unknown"
	FileFailureItemBlocked       FileFailureKind = "item_blocked"
	FileFailureCollision         FileFailureKind = "collision"
	FileFailureOutput            FileFailureKind = "output"
	FileFailureSourceChanged     FileFailureKind = "source_changed"
	FileFailureSourceUnavailable FileFailureKind = "source_unavailable"
	FileFailureShareStopped      FileFailureKind = "share_stopped"
	FileFailureTimedOut          FileFailureKind = "timed_out"
	FileFailureInterrupted       FileFailureKind = "interrupted"
	FileFailureTransfer          FileFailureKind = "transfer"
)

func (kind FileFailureKind) Valid() bool {
	switch kind {
	case FileFailureUnknown,
		FileFailureItemBlocked,
		FileFailureCollision,
		FileFailureOutput,
		FileFailureSourceChanged,
		FileFailureSourceUnavailable,
		FileFailureShareStopped,
		FileFailureTimedOut,
		FileFailureInterrupted,
		FileFailureTransfer:
		return true
	default:
		return false
	}
}

// FileFailure is the privacy-safe per-file outcome projected at settlement time
// so CLI and desktop presenters render a closed domain value without inspecting
// transfer fault codes or reconstructing task-level context.
type FileFailure struct {
	Path      string
	Kind      FileFailureKind
	ItemBlock transfer.ItemBlockReason
}

func (f FileFailure) Valid() bool {
	if !f.Kind.Valid() {
		return false
	}
	if f.Kind == FileFailureItemBlocked {
		return f.ItemBlock.Valid()
	}
	return f.ItemBlock == 0
}

// DirectoryFailureKind is the closed consumer-facing classification for a
// directory that did not complete during a receive transfer job.
type DirectoryFailureKind string

const (
	DirectoryFailureUnavailable   DirectoryFailureKind = "unavailable"
	DirectoryFailureOutput        DirectoryFailureKind = "output"
	DirectoryFailureSourceChanged DirectoryFailureKind = "source_changed"
)

func (kind DirectoryFailureKind) Valid() bool {
	switch kind {
	case DirectoryFailureUnavailable,
		DirectoryFailureOutput,
		DirectoryFailureSourceChanged:
		return true
	default:
		return false
	}
}

// DirectoryFailure is the privacy-safe per-directory outcome projected at
// settlement time.
type DirectoryFailure struct {
	Path string
	Kind DirectoryFailureKind
}

func (d DirectoryFailure) Valid() bool { return d.Kind.Valid() }

// ItemFailures is the bounded consumer-facing projection of unfinished files
// and directories produced when a receive attempt settles.
type ItemFailures struct {
	Files       []FileFailure
	Directories []DirectoryFailure
	Omitted     uint64
}

func settledItemFailures(input SettlementInput, stop ShareStopSource) ItemFailures {
	shareStopped := stop != ShareStopUnconfirmed
	waitTimedOut := !shareStopped &&
		IsTerminalSessionTransportFault(input.Result.TerminationFault) &&
		errors.Is(input.ReplacementError, relayset.ErrReceiverWaitExpired)
	return projectItemFailures(input.Result, shareStopped, waitTimedOut)
}

func projectItemFailures(result transfer.JobResult, shareStopped, waitTimedOut bool) ItemFailures {
	var projected ItemFailures
	if len(result.Files) != 0 {
		projected.Files = make([]FileFailure, 0, len(result.Files))
		for _, item := range result.Files {
			projected.Files = append(projected.Files, classifyFileFailure(item, shareStopped, waitTimedOut))
		}
	}
	if len(result.Directories) != 0 {
		projected.Directories = make([]DirectoryFailure, 0, len(result.Directories))
		for _, item := range result.Directories {
			projected.Directories = append(projected.Directories, classifyDirectoryFailure(item))
		}
	}
	projected.Omitted = saturatingAddUint64(result.OmittedFileFailures, result.OmittedDirectoryFailures)
	return projected
}

func classifyFileFailure(item transfer.FileJobFailure, shareStopped, waitTimedOut bool) FileFailure {
	if _, blocked, ok := item.Settlement.ItemBlock(); ok {
		return FileFailure{Path: item.Path, Kind: FileFailureItemBlocked, ItemBlock: blocked}
	}
	if item.Settlement.Kind() == transfer.FileCollision {
		return FileFailure{Path: item.Path, Kind: FileFailureCollision}
	}
	// Concrete settlement, source, output, or transfer faults outrank caller
	// interruption so a real failure is never masked by cancellation.
	if item.SettlementFault.Valid() {
		return FileFailure{Path: item.Path, Kind: classifyFileFault(item.SettlementFault)}
	}
	if item.Fault.SourceChanged() {
		return FileFailure{Path: item.Path, Kind: FileFailureSourceChanged}
	}
	if canAttributeTransportTeardown(item) {
		if kind, ok := attributeTransportTeardown(item.Fault, shareStopped, waitTimedOut); ok {
			return FileFailure{Path: item.Path, Kind: kind}
		}
	}
	if item.Fault.Valid() {
		return FileFailure{Path: item.Path, Kind: classifyFileFault(item.Fault)}
	}
	// A definite FileFailed settlement without a fault (for example a recovered
	// prior retirement whose original cause cannot be authenticated) still
	// outranks interruption without inventing a transfer or output blame.
	if item.Settlement.Kind() == transfer.FileFailed {
		return FileFailure{Path: item.Path, Kind: FileFailureUnknown}
	}
	switch item.Interruption {
	case transfer.TransferInterruptionCanceled:
		return FileFailure{Path: item.Path, Kind: FileFailureInterrupted}
	case transfer.TransferInterruptionDeadline:
		return FileFailure{Path: item.Path, Kind: FileFailureTimedOut}
	default:
		return FileFailure{Path: item.Path, Kind: FileFailureUnknown}
	}
}

// Pre-transaction admission/lookup failures canceled by a concurrent discovery
// transport fault carry a zero FileSettlement with no SettlementFailure. Both
// those and verified FilePaused transactions inherit job-level stop/timeout
// attribution, while definite FileFailed or failed settlement attempts stay
// distinct.
func canAttributeTransportTeardown(item transfer.FileJobFailure) bool {
	if item.Settlement.Kind() == transfer.FilePaused {
		return true
	}
	return item.Settlement.Kind() == 0 && item.SettlementFailure == nil
}

func attributeTransportTeardown(
	value transferfault.Fault,
	shareStopped, waitTimedOut bool,
) (FileFailureKind, bool) {
	// A confirmed stop explains both session-terminal transport closures and
	// output-pause transport exhaustion (such as all relays stopping while
	// routes drain), but never file-local or non-transport faults.
	if shareStopped && isJobStoppingSessionTransport(value) {
		return FileFailureShareStopped, true
	}
	// Replacement wait-timeout expiry only attaches to terminal SessionTransport
	// faults and is proved at settlement time from ReplacementError, never from
	// unrelated cleanup or shutdown deadlines.
	if waitTimedOut && IsTerminalSessionTransportFault(value) {
		return FileFailureTimedOut, true
	}
	return "", false
}

func isJobStoppingSessionTransport(value transferfault.Fault) bool {
	code, ok := value.SessionCode()
	return ok && code == transferfault.SessionTransport && value.Scope() >= transferfault.ScopeOutputPause
}

func classifyFileFault(value transferfault.Fault) FileFailureKind {
	switch value.Domain() {
	case transferfault.DomainOutput, transferfault.DomainCheckpoint:
		return FileFailureOutput
	case transferfault.DomainSource:
		return FileFailureSourceUnavailable
	case transferfault.DomainSession, transferfault.DomainCatalog:
		return FileFailureTransfer
	default:
		return FileFailureUnknown
	}
}

func classifyDirectoryFailure(item transfer.DirectoryJobFailure) DirectoryFailure {
	kind := DirectoryFailureUnavailable
	switch {
	case item.Fault.SourceChanged():
		kind = DirectoryFailureSourceChanged
	case item.Fault.Domain() == transferfault.DomainOutput || item.Fault.Domain() == transferfault.DomainCheckpoint:
		kind = DirectoryFailureOutput
	}
	return DirectoryFailure{Path: item.Path, Kind: kind}
}

func firstItemFailure(r transfer.JobResult) (Failure, bool) {
	f := r.Progress.FileOutcomes
	for _, v := range []struct {
		count uint64
		kind  LocalFailure
	}{
		{f.RevisionConflictFiles, LocalRevisionConflict},
		{f.CheckpointInvalidFiles, LocalCheckpointInvalid},
		{f.OwnedObjectUnknownFiles, LocalOwnedObjectUnknown},
		{f.CollisionFiles, LocalDestinationCollision},
	} {
		if v.count > 0 {
			return Failure{Local: v.kind}, true
		}
	}
	for _, d := range r.Directories {
		if d.Fault.Valid() {
			return Failure{Fault: d.Fault}, true
		}
	}
	for _, file := range r.Files {
		for _, fault := range []transferfault.Fault{file.Fault, file.SettlementFault} {
			if fault.Valid() {
				return Failure{Fault: fault}, true
			}
		}
	}
	return Failure{}, false
}
