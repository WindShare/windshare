//go:build windows || linux || darwin

package receive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

type fixedGetShapeResolver struct {
	decision ordinaryoutput.ShapeDecision
	err      error
	calls    int
	events   *[]string
	onProbe  func()
}

func (resolver *fixedGetShapeResolver) ResolveOrdinaryOutputShape(
	context.Context,
	transfer.SelectionSpec,
	ordinaryoutput.ShapeProbeBudget,
) (ordinaryoutput.ShapeDecision, error) {
	resolver.calls++
	if resolver.events != nil {
		*resolver.events = append(*resolver.events, "shape")
	}
	if resolver.onProbe != nil {
		resolver.onProbe()
	}
	return resolver.decision, resolver.err
}

type layoutRecordingGetOutputAuthority struct {
	getOutputAuthority
	selection transfer.SelectionSpec
	events    *[]string
	artifact  receivecontract.ArtifactSpec
}

type fixedLookupGetOutputAuthority struct {
	getOutputAuthority
	lookup getOutputLookup
}

func (authority fixedLookupGetOutputAuthority) SelectOperation(
	context.Context,
	transfer.SelectionSpec, receivecontract.OperationSelection,
) (getOutputLookup, error) {
	return authority.lookup, nil
}

func (authority *layoutRecordingGetOutputAuthority) SelectOperation(
	context.Context,
	transfer.SelectionSpec, receivecontract.OperationSelection,
) (getOutputLookup, error) {
	*authority.events = append(*authority.events, "lookup")
	return getOutputLookup{Kind: getOutputLookupCreateReady, Reservation: authority}, nil
}

func (authority *layoutRecordingGetOutputAuthority) Create(
	_ context.Context,
	artifact receivecontract.ArtifactSpec,
) (getOutputOperation, error) {
	*authority.events = append(*authority.events, "create")
	authority.artifact = artifact
	tree, ok := artifact.DirectoryTree()
	if !ok {
		return getOutputOperation{}, errGetOutputReservationContract
	}
	var requestedName string
	fileLike := false
	switch tree.Kind() {
	case receivecontract.DirectoryTreeSingleFile:
		single, _ := tree.SingleFile()
		requestedName, fileLike = single.SuggestedName, true
	case receivecontract.DirectoryTreeResultRoot:
		root, _ := tree.ResultRoot()
		requestedName = root.Name()
	default:
		return getOutputOperation{}, errGetOutputReservationContract
	}
	var operationID receivecontract.OperationID
	operationID[0] = 1
	var reservationID receivecontract.DestinationReservationID
	reservationID[0] = 2
	var authorityRef receivecontract.AuthorityRef
	authorityRef[0] = 3
	reservedName, err := receivecontract.CollisionName(operationID, requestedName, 0, fileLike)
	if err != nil {
		return getOutputOperation{}, err
	}
	reservation, err := receivecontract.NewNativeNamedEntryReservation(
		operationID,
		reservationID,
		artifact,
		authorityRef,
		reservedName,
		reservedName,
		0,
	)
	if err != nil {
		return getOutputOperation{}, err
	}
	plan, err := receivecontract.NewDirectTreePlan(artifact, reservation)
	if err != nil {
		return getOutputOperation{}, err
	}
	intent, err := transfer.NewReceiveIntent(authority.selection, artifact, plan)
	if err != nil {
		return getOutputOperation{}, err
	}
	return getOutputOperation{Intent: intent, Materializer: testUnusedMaterializer{}}, nil
}

func TestResolveGetOutputOperationReopensBeforeShapeAndRefusesConcurrentLease(t *testing.T) {
	ctx := context.Background()
	rootPath := newCLICertifiedOutputTestRoot(t)
	openAuthority := func() getOutputAuthority {
		authority, err := (filesystem.FilesystemOutput{RootPath: rootPath, CreateRoot: true}).NewOutputAuthority(OutputConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if err := authority.PrepareDestination(ctx); err != nil {
			_ = authority.Close()
			t.Fatal(err)
		}
		return authority
	}
	selection := getReopenSelection(t, true, nil)
	decision, err := ordinaryoutput.NewSyntheticSelectionShape(ordinaryoutput.ShapeFallbackMultipleRoots)
	if err != nil {
		t.Fatal(err)
	}

	firstAuthority := openAuthority()
	firstResolver := &fixedGetShapeResolver{decision: decision}
	first, err := resolveGetOutputOperation(ctx, firstAuthority, firstResolver, selection, OutputCreateOrResume, receivecontract.OperationID{})
	if err != nil {
		t.Fatal(err)
	}
	firstDestination, firstAdjusted, err := getOperationDestination(rootPath, first.operation)
	if err != nil {
		t.Fatal(err)
	}
	if first.lookup != getOutputLookupCreateReady || firstResolver.calls != 1 || firstAdjusted || firstDestination == "" {
		t.Fatalf("first admission=%+v shape_calls=%d", first, firstResolver.calls)
	}
	if err := firstAuthority.Close(); err != nil {
		t.Fatal(err)
	}

	activeAuthority := openAuthority()
	reopenResolver := &fixedGetShapeResolver{err: errors.New("active reopen must not resolve shape")}
	reopened, err := resolveGetOutputOperation(ctx, activeAuthority, reopenResolver, selection, OutputCreateOrResume, receivecontract.OperationID{})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.lookup != getOutputLookupReopened || reopenResolver.calls != 0 ||
		!reopened.operation.Intent.Equal(first.operation.Intent) {
		t.Fatalf("reopened admission=%+v shape_calls=%d", reopened, reopenResolver.calls)
	}

	contendingAuthority := openAuthority()
	contendingResolver := &fixedGetShapeResolver{err: errors.New("lease contention must not resolve shape")}
	_, err = resolveGetOutputOperation(ctx, contendingAuthority, contendingResolver, selection, OutputCreateOrResume, receivecontract.OperationID{})
	if !errors.Is(err, errGetOutputOperationAlreadyRunning) || contendingResolver.calls != 0 {
		t.Fatalf("contending error=%v shape_calls=%d", err, contendingResolver.calls)
	}
	observation := getObservation{observationState: &observationState{}}
	if result := reportGetOutputAdmissionFailure(observation, "", err); result != stepLocalFailure ||
		observation.failureSnapshot().Code != FailureOutputOperationAlreadyRunning {
		t.Fatalf("matching operation lost its admission failure: %+v", observation.failureSnapshot())
	}
	if err := contendingAuthority.Close(); err != nil {
		t.Fatal(err)
	}
	if err := activeAuthority.Close(); err != nil {
		t.Fatal(err)
	}

	differentSelection := getReopenSelection(t, false, []string{"different.txt"})
	differentAuthority := openAuthority()
	differentResolver := &fixedGetShapeResolver{decision: decision}
	different, err := resolveGetOutputOperation(
		ctx, differentAuthority, differentResolver, differentSelection, OutputCreateOrResume, receivecontract.OperationID{})
	if err != nil {
		t.Fatal(err)
	}
	differentDestination, differentAdjusted, err := getOperationDestination(rootPath, different.operation)
	if err != nil {
		t.Fatal(err)
	}
	if different.lookup != getOutputLookupCreateReady || differentResolver.calls != 1 ||
		different.operation.Intent.OperationID() == first.operation.Intent.OperationID() ||
		!differentAdjusted || differentDestination == firstDestination {
		t.Fatalf("different admission=%+v shape_calls=%d", different, differentResolver.calls)
	}
	if err := differentAuthority.Close(); err != nil {
		t.Fatal(err)
	}

	finalAuthority := openAuthority()
	finalResolver := &fixedGetShapeResolver{err: errors.New("final reopen must not resolve shape")}
	final, err := resolveGetOutputOperation(ctx, finalAuthority, finalResolver, selection, OutputCreateOrResume, receivecontract.OperationID{})
	if err != nil {
		t.Fatal(err)
	}
	if final.lookup != getOutputLookupReopened || finalResolver.calls != 0 ||
		final.operation.Intent.OperationID() != first.operation.Intent.OperationID() {
		t.Fatalf("final admission=%+v shape_calls=%d", final, finalResolver.calls)
	}
	if err := finalAuthority.Close(); err != nil {
		t.Fatal(err)
	}

	firstJob, err := transfer.NewTransferJobID()
	if err != nil {
		t.Fatal(err)
	}
	secondJob, err := transfer.NewTransferJobID()
	if err != nil {
		t.Fatal(err)
	}
	if firstJob == secondJob || bytes.Equal(first.operation.Intent.OperationID().Bytes(), firstJob.Bytes()) ||
		bytes.Equal(first.operation.Intent.OperationID().Bytes(), secondJob.Bytes()) {
		t.Fatal("stable operation identity was reused as per-run transfer job identity")
	}
}

func getReopenSelection(t *testing.T, wholeShare bool, paths []string) transfer.SelectionSpec {
	t.Helper()
	var share catalog.ShareInstance
	share[0] = 1
	var root catalog.DirectoryID
	root[0] = 2
	var (
		rules transfer.SelectionRules
		err   error
	)
	if wholeShare {
		rules, err = transfer.NewSelectionRules(true, nil)
	} else {
		rules, err = transfer.NewPathSelectionRules(paths)
	}
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(share, root, rules)
	if err != nil {
		t.Fatal(err)
	}
	return selection
}

func newCLICertifiedOutputTestRoot(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	testBase := filepath.Join(home, ".windshare-test-temp")
	if err := os.MkdirAll(testBase, 0o700); err != nil {
		t.Fatal(err)
	}
	reserved, err := os.MkdirTemp(testBase, ".windshare-cli-reopen-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(reserved); err != nil {
			t.Errorf("remove certified CLI output test root: %v", err)
		}
	})
	return reserved
}

func TestResolveGetOutputOperationRejectsMissingAuthorityOrSelection(t *testing.T) {
	resolver := &fixedGetShapeResolver{}
	if _, err := resolveGetOutputOperation(
		context.Background(), nil, resolver, transfer.SelectionSpec{}, OutputCreateOrResume, receivecontract.OperationID{}); !errors.Is(err, errGetOutputReservationContract) {
		t.Fatalf("error=%v", err)
	}
}

func TestResolveGetOutputOperationStopsOnOwnedLookupStateBeforeShape(t *testing.T) {
	selection := getReopenSelection(t, true, nil)
	var blocking receivecontract.OperationID
	blocking[0] = 0x62
	tests := []struct {
		name           string
		lookup         getOutputLookup
		want           error
		wantCode       FailureCode
		wantReason     RecoveryReason
		wantInspection bool
		wantOp         receivecontract.OperationID
		wantAttn       output.AttentionReason
	}{
		{
			name:       "lease already running",
			lookup:     getOutputLookup{Kind: getOutputLookupAlreadyRunning, BlockingOperation: blocking},
			want:       errGetOutputOperationAlreadyRunning,
			wantCode:   FailureOutputOperationAlreadyRunning,
			wantReason: RecoveryTransferFailure,
			wantOp:     blocking,
		},
		{
			name:           "operation needs attention",
			lookup:         getOutputLookup{Kind: getOutputLookupNeedsAttention, Attention: output.AttentionCleanup, BlockingOperation: blocking},
			want:           errGetOutputOperationNeedsAttention,
			wantCode:       FailureOutputNeedsAttention,
			wantReason:     RecoveryOutputAttention,
			wantInspection: true,
			wantOp:         blocking,
			wantAttn:       output.AttentionCleanup,
		},
		{
			name:       "multiple matches are ambiguous",
			lookup:     getOutputLookup{Kind: getOutputLookupAmbiguous},
			want:       errGetOutputOperationAmbiguous,
			wantCode:   FailureOutputOwnership,
			wantReason: RecoveryTransferFailure,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := &fixedGetShapeResolver{err: errors.New("lookup state must stop shape resolution")}
			_, err := resolveGetOutputOperation(
				context.Background(),
				fixedLookupGetOutputAuthority{lookup: test.lookup},
				resolver,
				selection, OutputCreateOrResume, receivecontract.OperationID{})
			if !errors.Is(err, test.want) || resolver.calls != 0 {
				t.Fatalf("error=%v shape_calls=%d", err, resolver.calls)
			}
			observation := newObservation(task.Control{}, false, nil)
			step := reportGetOutputAdmissionFailure(observation, "", err)
			for _, cleanupErr := range []error{nil, errors.New("teardown cleanup failed")} {
				settled := settlePreparationFailure(step, observation.failureSnapshot(), nil, cleanupErrors{output: cleanupErr})
				wantInspection := test.wantInspection || cleanupErr != nil
				if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
					!settled.Value.Operation.IsZero() ||
					settled.Value.Recovery.Retention != RetentionNone ||
					settled.Value.Recovery.Reason != test.wantReason ||
					settled.Value.Recovery.NeedsInspection() != wantInspection ||
					!settled.Value.Recovery.RetryableAfterInspection() ||
					settled.Value.BlockingOperation != test.wantOp ||
					settled.Value.OutputAttention != test.wantAttn {
					t.Fatalf("cleanupErr=%v settled preparation failure = %+v", cleanupErr, settled)
				}
				failure, hasFailure := errors.AsType[Failure](settled.Err)
				if !hasFailure || failure.Code != test.wantCode {
					t.Fatalf("cleanupErr=%v primary failure = (%+v, %t), want code %d", cleanupErr, failure, hasFailure, test.wantCode)
				}
				if cleanupErr != nil && (errors.Is(settled.Err, cleanupErr) || !errors.Is(settled.CleanupError, cleanupErr) ||
					settled.CleanupClass != task.FailureLocal || !settled.Settlement.Valid()) {
					t.Fatalf("cleanupErr violated orthogonal cleanup contract: settled=%+v", settled)
				}
			}
		})
	}
}

func TestResolveGetOutputOperationComposesAllOrdinaryLayouts(t *testing.T) {
	selection := getReopenSelection(t, true, nil)
	var file catalog.FileID
	file[0] = 3
	var directory catalog.DirectoryID
	directory[0] = 4
	single, err := ordinaryoutput.NewSingleFileShape(file, "docs/report.txt")
	if err != nil {
		t.Fatal(err)
	}
	complete, err := ordinaryoutput.NewCompleteDirectoryShape(directory, "photos")
	if err != nil {
		t.Fatal(err)
	}
	partial, err := ordinaryoutput.NewPartialDirectoryShape(directory, "photos")
	if err != nil {
		t.Fatal(err)
	}
	synthetic, err := ordinaryoutput.NewSyntheticSelectionShape(ordinaryoutput.ShapeFallbackMultipleRoots)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		decision   ordinaryoutput.ShapeDecision
		layoutKind receivecontract.DirectoryTreeLayoutKind
		rootClass  receivecontract.ResultRootClass
		outputName string
		sourcePath string
	}{
		{name: "single file", decision: single, layoutKind: receivecontract.DirectoryTreeSingleFile, outputName: "report.txt", sourcePath: "docs/report.txt"},
		{name: "complete directory", decision: complete, layoutKind: receivecontract.DirectoryTreeResultRoot, rootClass: receivecontract.ResultRootCompleteDirectory, outputName: "photos", sourcePath: "photos"},
		{name: "partial directory", decision: partial, layoutKind: receivecontract.DirectoryTreeResultRoot, rootClass: receivecontract.ResultRootDirectorySelection, outputName: "photos-selection", sourcePath: "photos"},
		{name: "synthetic selection", decision: synthetic, layoutKind: receivecontract.DirectoryTreeResultRoot, rootClass: receivecontract.ResultRootSyntheticSelection, outputName: "windshare"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			events := make([]string, 0, 3)
			authority := &layoutRecordingGetOutputAuthority{selection: selection, events: &events}
			resolver := &fixedGetShapeResolver{decision: test.decision, events: &events}
			_, err := resolveGetOutputOperation(
				context.Background(), authority, resolver, selection, OutputCreateOrResume, receivecontract.OperationID{})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(events, ",") != "lookup,shape,create" {
				t.Fatalf("admission events=%v", events)
			}
			tree, ok := authority.artifact.DirectoryTree()
			if !ok || tree.Kind() != test.layoutKind {
				t.Fatalf("directory tree kind=%d present=%v", tree.Kind(), ok)
			}
			if test.layoutKind == receivecontract.DirectoryTreeSingleFile {
				singleFile, ok := tree.SingleFile()
				if !ok || singleFile.SuggestedName != test.outputName || singleFile.SourcePath != test.sourcePath {
					t.Fatalf("single-file layout=%+v present=%v", singleFile, ok)
				}
				return
			}
			root, ok := tree.ResultRoot()
			if !ok || root.Class() != test.rootClass || root.Name() != test.outputName || root.SourcePath() != test.sourcePath {
				t.Fatalf("result-root layout class=%d name=%q source=%q present=%v", root.Class(), root.Name(), root.SourcePath(), ok)
			}
		})
	}
}

type testUnusedMaterializer struct{}

func (testUnusedMaterializer) OpenDirectTree(context.Context, transfer.ReceiveIntent) (transfer.DirectTreeSession, error) {
	return nil, errors.New("unexpected materializer open")
}

func TestResolveGetOutputOperationRejectsConcurrentAutomaticCreateDuringShapeProbe(t *testing.T) {
	ctx := context.Background()
	rootPath := newCLICertifiedOutputTestRoot(t)
	openAuthority := func() getOutputAuthority {
		t.Helper()
		authority, err := (filesystem.FilesystemOutput{RootPath: rootPath, CreateRoot: true}).NewOutputAuthority(OutputConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if err := authority.PrepareDestination(ctx); err != nil {
			_ = authority.Close()
			t.Fatal(err)
		}
		return authority
	}
	selection := getReopenSelection(t, true, nil)
	decision, err := ordinaryoutput.NewSyntheticSelectionShape(ordinaryoutput.ShapeFallbackMultipleRoots)
	if err != nil {
		t.Fatal(err)
	}

	var firstAuthority getOutputAuthority
	var firstAdmitted getOutputAdmission
	var firstErr error

	secondAuthority := openAuthority()
	secondResolver := &fixedGetShapeResolver{
		decision: decision,
		onProbe: func() {
			// Simulate another default `wind get` finishing lookup+create while
			// this instance is in flight resolving remote output shape.
			firstAuthority = openAuthority()
			firstAdmitted, firstErr = resolveGetOutputOperation(
				ctx, firstAuthority, &fixedGetShapeResolver{decision: decision},
				selection, OutputCreateOrResume, receivecontract.OperationID{},
			)
		},
	}

	_, err = resolveGetOutputOperation(
		ctx, secondAuthority, secondResolver, selection, OutputCreateOrResume, receivecontract.OperationID{},
	)
	if firstErr != nil {
		t.Fatalf("first concurrent admission failed: %v", firstErr)
	}
	if !errors.Is(err, errGetOutputOperationAlreadyRunning) {
		t.Fatalf("second concurrent admission error = %v, want errGetOutputOperationAlreadyRunning", err)
	}
	observation := getObservation{observationState: &observationState{}}
	if step := reportGetOutputAdmissionFailure(observation, "", err); step != stepLocalFailure ||
		observation.failureSnapshot().Code != FailureOutputOperationAlreadyRunning {
		t.Fatalf("concurrent create failure projection = (step=%v, snapshot=%+v)", step, observation.failureSnapshot())
	}

	if err := secondAuthority.Close(); err != nil {
		t.Fatal(err)
	}
	if err := firstAuthority.Close(); err != nil {
		t.Fatal(err)
	}

	thirdAuthority := openAuthority()
	defer func() {
		if closeErr := thirdAuthority.Close(); closeErr != nil {
			t.Errorf("close third authority: %v", closeErr)
		}
	}()
	reopenResolver := &fixedGetShapeResolver{err: errors.New("automatic reopen must not resolve shape")}
	reopened, err := resolveGetOutputOperation(
		ctx, thirdAuthority, reopenResolver, selection, OutputCreateOrResume, receivecontract.OperationID{},
	)
	if err != nil {
		t.Fatalf("third automatic admission failed: %v", err)
	}
	if reopened.lookup != getOutputLookupReopened || reopenResolver.calls != 0 ||
		!reopened.operation.Intent.Equal(firstAdmitted.operation.Intent) {
		t.Fatalf("third admission = %+v, want reopen of %x", reopened, firstAdmitted.operation.Intent.OperationID().Bytes())
	}
}
