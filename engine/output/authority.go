// Package output owns destination acquisition and receive output contracts.
package output

import (
	"context"
	"errors"
	"slices"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

const MaxNameAdjustmentSamples = 20

// NameAdjustment records one logical name or path saved under a compatible
// physical spelling: relative to the destination directory for nested items, or
// the destination entry name itself when the top-level root or single file was
// repaired.
type NameAdjustment struct {
	LogicalPath  string
	PhysicalPath string
}

// NameAdjustmentSummary is a bounded value snapshot of compatible-name repairs
// materialized by an output backend. Count is exact; Samples is capped.
type NameAdjustmentSummary struct {
	Count   uint64
	Samples []NameAdjustment
}

func (summary NameAdjustmentSummary) Empty() bool {
	return summary.Count == 0 && len(summary.Samples) == 0
}

func (summary NameAdjustmentSummary) Valid() bool {
	if summary.Count == 0 {
		return len(summary.Samples) == 0
	}
	if len(summary.Samples) == 0 || uint64(len(summary.Samples)) > summary.Count || len(summary.Samples) > MaxNameAdjustmentSamples {
		return false
	}
	for _, sample := range summary.Samples {
		if sample.LogicalPath == "" || sample.PhysicalPath == "" || sample.LogicalPath == sample.PhysicalPath {
			return false
		}
	}
	return true
}

func (summary NameAdjustmentSummary) Clone() NameAdjustmentSummary {
	return NameAdjustmentSummary{
		Count:   summary.Count,
		Samples: slices.Clone(summary.Samples),
	}
}

var ErrContract = errors.New("receive output authority violated its contract")
var ErrOperationAlreadyRunning = errors.New("receive output operation is already running")
var ErrOperationAmbiguous = errors.New("receive output operation ownership is ambiguous")

// A missing explicit selection cannot acquire permission to create a new
// download. Only CreateReady carries that reservation authority.
type LookupKind uint8

const (
	OutputLookupCreateReady LookupKind = iota + 1
	OutputLookupNotFound
	OutputLookupReopened
	OutputLookupAlreadyRunning
	OutputLookupNeedsAttention
	OutputLookupAmbiguous
)

// OperationRetirement reports the on-disk retirement state of an operation's
// private scratch control directory.
type OperationRetirement uint8

const (
	// OperationRetained reports that the scratch control directory has not
	// been retired and remains intact on disk.
	OperationRetained OperationRetirement = iota
	// OperationCleanupPending reports that retiring the scratch control
	// directory failed and requires later cleanup.
	OperationCleanupPending
	// OperationCleanupReview means delivery is unaffected but an unverified
	// temporary file requires user review before cleanup can finish.
	OperationCleanupReview
	// OperationRetired releases the task reservation. Unrelated entries can
	// remain in the former scratch directory without requiring a retry.
	OperationRetired
)

func (retirement OperationRetirement) Valid() bool {
	return retirement <= OperationRetired
}

// Operation couples immutable intent with the authority that can open it.
// It does not expose a filesystem path or a provider-specific operation handle.
type OperationControl interface {
	// Idle reports whether this binding still owns the operation between output sessions.
	Idle() bool
	// Retirement reports the on-disk retirement state of this operation's
	// scratch control directory.
	Retirement() OperationRetirement
	// Discard drops unfinished output: it retires the scratch control
	// directory and, when no files were delivered, best-effort removes a
	// verified result folder holding only empty directories.
	Discard(context.Context) error
	// Retire retires a finished operation's scratch control directory and
	// keeps every destination entry, including published empty directories.
	Retire(context.Context) error
	// NameAdjustments returns a bounded value snapshot of compatible-name
	// repairs made for this operation. It remains readable after terminal close.
	NameAdjustments() NameAdjustmentSummary
}

type Operation struct {
	RecoveryScope receivecontract.RecoveryScope
	Intent        transfer.ReceiveIntent
	Materializer  transfer.DirectTreeMaterializer
	Control       OperationControl
	// Destination is an optional provider-owned display label, never output authority.
	Destination         string
	DestinationAdjusted bool
}

func (o Operation) Valid() bool {
	return !o.Intent.IsZero() && o.Materializer != nil
}

type Reservation interface {
	Create(context.Context, receivecontract.ArtifactSpec) (Operation, error)
}

// AttentionError preserves an admission reason and optional blocking persisted
// operation ID through application settlement without claiming ownership of it.
type AttentionError struct {
	Reason    AttentionReason
	Operation receivecontract.OperationID
}

func (err *AttentionError) Error() string {
	return "retained output needs attention: " + string(err.Reason)
}

// AlreadyRunningError preserves the existing running operation ID when
// destination admission rejects a duplicate start or creation re-check.
type AlreadyRunningError struct {
	Operation receivecontract.OperationID
}

func (err *AlreadyRunningError) Error() string {
	return ErrOperationAlreadyRunning.Error()
}

func (err *AlreadyRunningError) Unwrap() error {
	return ErrOperationAlreadyRunning
}

type Lookup struct {
	Attention         AttentionReason
	Kind              LookupKind
	Operation         Operation
	BlockingOperation receivecontract.OperationID
	Reservation       Reservation
}

func (lookup Lookup) Valid() bool {
	switch lookup.Kind {
	case OutputLookupCreateReady:
		return !lookup.Operation.Valid() && lookup.Reservation != nil && lookup.BlockingOperation.IsZero()
	case OutputLookupNotFound, OutputLookupAmbiguous:
		return !lookup.Operation.Valid() && lookup.Reservation == nil && lookup.BlockingOperation.IsZero()
	case OutputLookupAlreadyRunning, OutputLookupNeedsAttention:
		return !lookup.Operation.Valid() && lookup.Reservation == nil
	case OutputLookupReopened:
		return lookup.Operation.Valid() && lookup.Reservation == nil && lookup.BlockingOperation.IsZero()
	default:
		return false
	}
}

// Authority owns one caller-selected destination container across preparation,
// operation selection/creation, and terminal release. PrepareDestination binds
// an existing container or preflights a missing creatable destination before
// connecting; providers that defer directory creation until writing may surface
// FailureDestinationBinding from SelectOperation or Reservation.Create.
type Authority interface {
	// DiscardMatching visits idle checkpoints in the bound destination only.
	// Each candidate is revalidated under its own lock. Reports are synchronous
	// and independent of the currently selected operation and of scan errors.
	DiscardMatching(ctx context.Context, match transfer.RecoveryMatch, report func(transfer.CheckpointDiscard)) error
	PrepareDestination(context.Context) error
	SelectOperation(context.Context, transfer.SelectionSpec, receivecontract.OperationSelection) (Lookup, error)
	Close() error
}
type Config struct {
	RecoveryScope receivecontract.RecoveryScope
	Diagnostics   diagnostics.Sink
}
type Factory interface {
	NewOutputAuthority(Config) (Authority, error)
}
type FactoryFunc func(Config) (Authority, error)

func (f FactoryFunc) NewOutputAuthority(c Config) (Authority, error) {
	if f == nil {
		return nil, ErrContract
	}
	return f(c)
}
