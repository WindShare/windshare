package recovery

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/output"
)

type recoveryTestAuthority struct {
	snapshot     Snapshot
	listErr      error
	listCalls    int
	discardCalls int
	discardID    receivecontract.OperationID
	report       DiscardReport
	discardErr   error
}

func (authority *recoveryTestAuthority) List(context.Context) (Snapshot, error) {
	authority.listCalls++
	return authority.snapshot, authority.listErr
}

func (authority *recoveryTestAuthority) Discard(_ context.Context, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (DiscardReport, error) {
	authority.discardCalls++
	authority.discardID = id
	return authority.report, authority.discardErr
}

func TestInventoryFreezesSelectionIdentityAndNeverUsesDisplayOrdinals(t *testing.T) {
	first := testResumeOperation("1", OperationResumable)
	second := testResumeOperation("2", OperationIncomplete)
	authority := &recoveryTestAuthority{snapshot: Snapshot{Operations: []Operation{second, first}}}
	inventory, err := Inspect(context.Background(), authority)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil || snapshot.Operations[0].ID != first.ID {
		t.Fatalf("canonical snapshot=%+v err=%v", snapshot, err)
	}
	// Neither provider-owned slices nor client-edited snapshots can redirect the
	// identity that a previously displayed choice authorizes.
	authority.snapshot.Operations[0].ID = testResumeOperation("3", OperationIncomplete).ID
	snapshot.Operations[0].ID = testResumeOperation("4", OperationIncomplete).ID
	authority.report = DiscardReport{ID: first.ID, Status: Discarded}
	result := inventory.Discard(context.Background(), first.ID)
	if !result.Successful() || authority.discardID != first.ID || authority.discardCalls != 1 {
		t.Fatalf("discard=%+v authority=%+v", result, authority)
	}
	result = inventory.Discard(context.Background(), snapshot.Operations[0].ID)
	if result.Failure == nil || result.Failure.Kind != FailureChanged || authority.discardCalls != 1 {
		t.Fatalf("unlisted identity mutated authority: result=%+v calls=%d", result, authority.discardCalls)
	}
}

func TestDiscardRefusesUnverifiedRegistryAndRunningOperationsBeforeMutation(t *testing.T) {
	for _, test := range []struct {
		name            string
		registryUnknown bool
		running         bool
		kind            FailureKind
		reason          string
	}{
		{name: "registry", registryUnknown: true, kind: FailureNeedsAttention, reason: string(AttentionRegistry)},
		{name: "running", running: true, kind: FailureBusy, reason: "operation-already-running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			operation := testResumeOperation("1", OperationIncomplete)
			operation.Running = test.running
			authority := &recoveryTestAuthority{snapshot: Snapshot{
				Operations: []Operation{operation}, RegistryUnknown: test.registryUnknown,
			}}
			inventory, err := Inspect(context.Background(), authority)
			if err != nil {
				t.Fatal(err)
			}
			failure := inventory.CheckDiscard(operation.ID)
			if failure == nil || failure.Kind != test.kind || failure.Reason != test.reason {
				t.Fatalf("decision=%+v", failure)
			}
			result := inventory.Discard(context.Background(), operation.ID)
			if result.Failure == nil || result.Failure.Kind != test.kind || authority.discardCalls != 0 {
				t.Fatalf("result=%+v calls=%d", result, authority.discardCalls)
			}
		})
	}
}

func TestDiscardRecheckClassifiesLeaseRaceDisappearanceAndCancellation(t *testing.T) {
	tests := []struct {
		name string
		err  error
		kind FailureKind
	}{
		{"busy", output.ErrBusy, FailureBusy},
		{"missing component", fs.ErrNotExist, FailureNeedsAttention},
		{"changed-identity", output.ErrOperationChanged, FailureChanged},
		{"cancelled", context.Canceled, FailureCancelled},
		{"deadline", context.DeadlineExceeded, FailureCancelled},
		{"unverified", errors.New("ownership changed"), FailureNeedsAttention},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			operation := testResumeOperation("1", OperationIncomplete)
			authority := &recoveryTestAuthority{
				snapshot: Snapshot{Operations: []Operation{operation}}, discardErr: test.err,
			}
			inventory, err := Inspect(context.Background(), authority)
			if err != nil {
				t.Fatal(err)
			}
			result := inventory.Discard(context.Background(), operation.ID)
			if result.Successful() || result.Failure == nil || result.Failure.Kind != test.kind ||
				!errors.Is(result.Err, test.err) || authority.discardCalls != 1 {
				t.Fatalf("rechecked discard=%+v calls=%d", result, authority.discardCalls)
			}
		})
	}
}

func TestDiscardRetainsCleanupDebtAndCompletedCleanupWithCloseFailure(t *testing.T) {
	failure := errors.New("native cleanup or lease close failed")
	for _, test := range []struct {
		name      string
		status    DiscardStatus
		attention AttentionReason
		err       error
		success   bool
	}{
		{"discarded", Discarded, AttentionNone, nil, true},
		{"close failed after discard", Discarded, AttentionNone, failure, false},
		{"cleanup debt", DiscardCleanupPending, AttentionCleanup, failure, false},
		{"cleanup pending without cause", DiscardCleanupPending, AttentionNone, nil, false},
		{"attention", DiscardNeedsAttention, AttentionOperation, failure, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			operation := testResumeOperation("1", OperationIncomplete)
			authority := &recoveryTestAuthority{
				snapshot:   Snapshot{Operations: []Operation{operation}},
				report:     DiscardReport{ID: operation.ID, Status: test.status, Attention: test.attention},
				discardErr: test.err,
			}
			inventory, err := Inspect(context.Background(), authority)
			if err != nil {
				t.Fatal(err)
			}
			result := inventory.Discard(context.Background(), operation.ID)
			if result.Successful() != test.success || result.Report.Status != test.status ||
				result.Report.Attention != test.attention || result.Err != test.err || result.Failure != nil {
				t.Fatalf("settlement=%+v", result)
			}
		})
	}
}

func TestDiscardRejectsAnAuthorityResultForAnotherIdentityAndRetainsItsCause(t *testing.T) {
	operation := testResumeOperation("1", OperationIncomplete)
	cause := errors.New("close failed")
	authority := &recoveryTestAuthority{
		snapshot:   Snapshot{Operations: []Operation{operation}},
		report:     DiscardReport{ID: testResumeOperation("2", OperationIncomplete).ID, Status: Discarded},
		discardErr: cause,
	}
	inventory, err := Inspect(context.Background(), authority)
	if err != nil {
		t.Fatal(err)
	}
	result := inventory.Discard(context.Background(), operation.ID)
	if result.Report.Valid() || result.Successful() || !errors.Is(result.Err, ErrContract) ||
		!errors.Is(result.Err, cause) || result.Failure.Kind != FailureNeedsAttention {
		t.Fatalf("mismatched settlement=%+v", result)
	}
}

func TestInspectAndDiscardRejectInvalidOrCancelledBoundaries(t *testing.T) {
	operation := testResumeOperation("1", OperationIncomplete)
	valid := &recoveryTestAuthority{snapshot: Snapshot{Operations: []Operation{operation}}}
	var nilContext context.Context
	if _, err := Inspect(nilContext, valid); !errors.Is(err, ErrContract) {
		t.Fatalf("nil context=%v", err)
	}
	if _, err := Inspect(context.Background(), nil); !errors.Is(err, ErrContract) {
		t.Fatalf("nil authority=%v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Inspect(cancelled, valid); !errors.Is(err, context.Canceled) || valid.listCalls != 0 {
		t.Fatalf("cancelled inventory=%v calls=%d", err, valid.listCalls)
	}
	for _, provider := range []*recoveryTestAuthority{
		{listErr: fs.ErrPermission},
		{snapshot: Snapshot{Operations: []Operation{operation, operation}}},
		{snapshot: Snapshot{Operations: []Operation{{}}}},
	} {
		if _, err := Inspect(context.Background(), provider); err == nil {
			t.Fatal("invalid provider accepted")
		}
	}
	inventory, err := Inspect(context.Background(), valid)
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{nil, cancelled} {
		result := inventory.Discard(ctx, operation.ID)
		if result.Failure == nil || valid.discardCalls != 0 {
			t.Fatalf("invalid discard=%+v calls=%d", result, valid.discardCalls)
		}
	}
	if result := inventory.Discard(context.Background(), receivecontract.OperationID{}); result.Failure == nil {
		t.Fatal("empty identity accepted")
	}
}

func TestReviewTargetDoesNotAuthorizeReplacement(t *testing.T) {
	item := BlockedItem{ArtifactPath: "tree/file", PathKnown: true, Reason: BlockedRevisionConflict, RestartID: "token"}
	for _, target := range []receivecontract.ReviewTarget{
		{Kind: receivecontract.ReviewDirectory, Path: "."},
		{Kind: receivecontract.ReviewDestinationFile, Path: "tree/file"},
		{Kind: receivecontract.ReviewTemporaryFile, Path: "../outside.part"},
		{Kind: receivecontract.ReviewTemporaryFile, Path: "."},
		{Kind: receivecontract.ReviewTemporaryFile, Path: "/outside.part"},
		{Kind: receivecontract.ReviewTemporaryFile, Path: "C:/outside.part"},
		{Kind: receivecontract.ReviewTemporaryFile, Path: "dir\\outside.part"},
		{Kind: "unknown", Path: "tree/file"},
	} {
		item.ReviewTarget = target
		if item.Valid() {
			t.Fatalf("accepted checkpoint replacement for %+v", target)
		}
	}
	item.ReviewTarget = receivecontract.ReviewTarget{Kind: receivecontract.ReviewTemporaryFile, Path: "op/file.part"}
	if !item.Valid() {
		t.Fatal("revision restart lost its checkpoint")
	}
	item.Reason = BlockedPublicationUnknown
	if item.Valid() {
		t.Fatal("publication ambiguity authorized a restart")
	}
}

func TestDestinationCollisionCarriesOnlyInspectionAuthority(t *testing.T) {
	public := receivecontract.ReviewTarget{Kind: receivecontract.ReviewDestinationFile, Path: "tree/repaired.bin"}
	private := receivecontract.ReviewTarget{Kind: receivecontract.ReviewTemporaryFile, Path: "op/file.part"}
	item := BlockedItem{ArtifactPath: "tree/file", PathKnown: true, Reason: BlockedDestinationCollision, ReviewTarget: public}
	if !item.Valid() {
		t.Fatal("destination review rejected")
	}
	item.RestartID = "token"
	if item.Valid() {
		t.Fatal("destination review authorized replacement")
	}
	item.RestartID = ""
	item.ReviewTarget = private
	if item.Valid() {
		t.Fatal("destination collision pointed at a private file")
	}
	item.Reason = BlockedOwnedObjectUnknown
	item.ConcurrentDestination = public
	if !item.Valid() {
		t.Fatal("simultaneous independent conflicts rejected")
	}
	item.ConcurrentDestination = private
	if item.Valid() {
		t.Fatal("private target accepted for the public conflict")
	}
}

func TestSnapshotAndReportCopiesProtectBlockedEvidence(t *testing.T) {
	operation := testResumeOperation("1", OperationIncomplete)
	operation.BlockedItems = []BlockedItem{{ArtifactPath: "tree/file", PathKnown: true, Reason: BlockedRevisionConflict}}
	authority := &recoveryTestAuthority{
		snapshot: Snapshot{Operations: []Operation{operation}},
		report:   DiscardReport{ID: operation.ID, Status: DiscardCleanupPending, BlockedItems: operation.BlockedItems},
	}
	inventory, err := Inspect(context.Background(), authority)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := inventory.Snapshot()
	first.Operations[0].BlockedItems[0].ArtifactPath = "other"
	second, _ := inventory.Snapshot()
	if second.Operations[0].BlockedItems[0].ArtifactPath != "tree/file" {
		t.Fatal("snapshot evidence was mutable")
	}
	result := inventory.Discard(context.Background(), operation.ID)
	authority.report.BlockedItems[0].ArtifactPath = "changed"
	if result.Report.BlockedItems[0].ArtifactPath != "tree/file" {
		t.Fatal("report retained mutable provider evidence")
	}
}

func TestFinalizedDeliveryCannotAdvertiseResumeProgress(t *testing.T) {
	op := testResumeOperation("5", OperationCleanupPending)
	op.Attention = AttentionUnclaimed
	op.Retained = &RetainedMetadata{
		PublishedFiles: 1, PublishedBytes: 12, Delivery: &FinalizedDelivery{CountersExact: true},
	}
	snapshot, err := NewSnapshot([]Operation{op}, false)
	if err != nil {
		t.Fatal(err)
	}
	op.Retained.Delivery.SourceOmittedEntries = 1
	if snapshot.Operations[0].Retained.Delivery.SourceOmittedEntries != 0 {
		t.Fatal("delivery changed after inventory publication")
	}
	op.Retained.StagedBytes = 1
	if op.Valid() {
		t.Fatal("finalized delivery claimed a reusable checkpoint")
	}
	op.Retained.StagedBytes = 0
	op.State, op.Attention = OperationResumable, AttentionNone
	if op.Valid() {
		t.Fatal("finalized delivery was resumable")
	}
}

func TestSnapshotCloneIsolatesRetainedMetadata(t *testing.T) {
	operation := testResumeOperation("5", OperationResumable)
	operation.Retained = &RetainedMetadata{
		DestinationName: "archive",
		PhysicalName:    "archive",
		EntryKind:       OperationKindDirectory,
		StagedBytes:     4096,
	}
	authority := &recoveryTestAuthority{snapshot: Snapshot{Operations: []Operation{operation}}}
	inventory, err := Inspect(context.Background(), authority)
	if err != nil {
		t.Fatal(err)
	}
	first, err := inventory.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	first.Operations[0].Retained.DestinationName = "mutated"
	second, err := inventory.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if second.Operations[0].Retained.DestinationName != "archive" {
		t.Fatalf("retained metadata was mutable: %+v", second.Operations[0].Retained)
	}
}

func TestRecoveryRetainsIndependentCloseFailuresAlongsidePrimaryFailure(t *testing.T) {
	for _, operation := range []string{"inspect", "discard without report", "discard cleanup pending"} {
		t.Run(operation, func(t *testing.T) {
			primaryCause := errors.New("checkpoint reconciliation failed")
			firstCloseCause := errors.New("operation lease close failed")
			secondCloseCause := errors.New("destination authority close failed")
			primary := annotatedFailure(primaryCause, output.FailureCheckpoint)
			firstClose := annotatedFailure(firstCloseCause, output.FailureClose)
			secondClose := annotatedFailure(secondCloseCause, output.FailureClose)
			mixed := fmt.Errorf("native recovery: %w", errors.Join(primary, errors.Join(firstClose, secondClose)))

			var err error
			if operation == "inspect" {
				_, err = Inspect(context.Background(), &recoveryTestAuthority{listErr: mixed})
				var failure *Failure
				if !errors.As(err, &failure) || failure.Detail.Stage != output.FailureCheckpoint {
					t.Fatalf("primary diagnostic changed: %v", err)
				}
			} else {
				listed := testResumeOperation("1", OperationIncomplete)
				report := DiscardReport{}
				if operation == "discard cleanup pending" {
					report = DiscardReport{ID: listed.ID, Status: DiscardCleanupPending}
				}
				inventory, inspectErr := Inspect(context.Background(), &recoveryTestAuthority{
					snapshot:   Snapshot{Operations: []Operation{listed}},
					report:     report,
					discardErr: mixed,
				})
				if inspectErr != nil {
					t.Fatal(inspectErr)
				}
				result := inventory.Discard(context.Background(), listed.ID)
				err = result.Err
				for _, cause := range []error{firstCloseCause, secondCloseCause} {
					if !errors.Is(result.CleanupError, cause) {
						t.Fatalf("cleanup lost release cause %v: %v", cause, result.CleanupError)
					}
				}
				if errors.Is(result.CleanupError, primaryCause) {
					t.Fatalf("primary failure was misclassified as release failure: %v", result.CleanupError)
				}
			}
			for _, cause := range []error{primaryCause, firstCloseCause, secondCloseCause} {
				if !errors.Is(err, cause) {
					t.Fatalf("recovery lost original cause %v: %v", cause, err)
				}
			}
		})
	}
}
