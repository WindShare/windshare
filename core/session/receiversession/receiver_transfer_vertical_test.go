package receiversession

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/internal/testoutputroot"
	"github.com/windshare/windshare/core/session/catalogflow"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestCompositeRuntimeTransferJobPublishesDurableFilesystemOutput(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
	defer sender.Close()
	defer receiver.Close()
	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	outputFixture := testoutputroot.New(t)
	outputRoot := outputFixture.RootPath
	authority, err := osfs.NewOutputAuthority(osfs.OutputConfig{
		RootPath: outputRoot, CreateRoot: outputFixture.CreateRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := authority.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, statErr := os.Stat(outputRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("output authority created its root before terminal selection: %v", statErr)
	}
	selection, err := transfer.NewSelectionSpec(
		receiver.Descriptor().ShareInstance(), receiver.Descriptor().SyntheticRoot(),
		rules,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.PrepareDestination(context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup, err := authority.SelectOperation(context.Background(), selection, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != osfs.OutputLookupCreateReady {
		t.Fatalf("native lookup = (%d, %v)", lookup.Kind(), err)
	}
	artifact, err := receivecontract.NewResultRootDirectoryTree(receivecontract.NewSyntheticSelectionResultRoot())
	if err != nil {
		t.Fatal(err)
	}
	operation, err := lookup.Create(context.Background(), artifact)
	if err != nil {
		t.Fatal(err)
	}
	intent, ok := operation.ReceiveIntent()
	if !ok {
		t.Fatal("native operation omitted receive intent")
	}
	jobID, err := transfer.NewTransferJobID()
	if err != nil {
		t.Fatal(err)
	}
	job, err := receiver.NewTransferJob(intent, jobID, operation, diagnostics.Sink{})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(context.Background())
	if result.Outcome != transfer.DirectTreeOutcomeSuccess ||
		result.Settlement.Kind() != transfer.DirectTreeSettlementSuccess ||
		result.SucceededFiles != 1 || result.TerminationCause != nil ||
		result.TransferJobID != jobID || result.ReceiveIntentDigest != intent.Digest() || result.ReceiveIntent.IsZero() {
		t.Fatalf("transfer result = %+v", result)
	}
	destination, _ := intent.MaterializationPlan().DestinationReservation()
	written, err := os.ReadFile(filepath.Join(outputRoot, destination.PhysicalName(), "folder", "file.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(written, fixture.fileData) {
		t.Fatal("durably published file changed bytes")
	}
	if fixture.contentStore.blockReads.Load() != 3 {
		t.Fatalf("durable job block reads = %d", fixture.contentStore.blockReads.Load())
	}
}

type countingCatalogVerifier struct {
	inner catalogflow.ObjectVerifier
	mu    sync.Mutex
	calls map[catalog.DirectoryID]int
}

func (v *countingCatalogVerifier) Verify(
	ctx context.Context,
	share catalog.ShareInstance,
	req catalogflow.ListRequest,
	object []byte,
) (catalogflow.VerifiedObject, error) {
	v.mu.Lock()
	v.calls[req.DirectoryID()]++
	v.mu.Unlock()
	return v.inner.Verify(ctx, share, req, object)
}

func (v *countingCatalogVerifier) count(dir catalog.DirectoryID) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls[dir]
}

func TestResolveShapeAndTransferJobReuseRootCatalogPageOnce(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)
	verifier := &countingCatalogVerifier{
		inner: fixture.receiverConfig.CatalogVerifier,
		calls: make(map[catalog.DirectoryID]int),
	}
	cfg := fixture.receiverConfig
	cfg.CatalogVerifier = verifier
	receiverFactory, err := NewFactory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	trackReceiverFactory(receiverFactory)
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, receiverFactory)
	defer sender.Close()
	defer receiver.Close()

	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(
		receiver.Descriptor().ShareInstance(), receiver.Descriptor().SyntheticRoot(), rules,
	)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := receiver.ResolveOrdinaryOutputShape(
		context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1,
	)
	if err != nil || decision.Kind() != ordinaryoutput.ShapeCompleteDirectory {
		t.Fatalf("ResolveOrdinaryOutputShape = (%+v, %v)", decision, err)
	}
	if got := verifier.count(fixture.syntheticRoot); got != 1 {
		t.Fatalf("root catalog RPCs after shape resolution = %d, want 1", got)
	}

	artifact, err := transfer.MaterializeOrdinaryOutputShape(decision)
	if err != nil {
		t.Fatal(err)
	}
	outputFixture := testoutputroot.New(t)
	authority, err := osfs.NewOutputAuthority(osfs.OutputConfig{
		RootPath: outputFixture.RootPath, CreateRoot: outputFixture.CreateRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authority.Close() })
	if err := authority.PrepareDestination(context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup, err := authority.SelectOperation(context.Background(), selection, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != osfs.OutputLookupCreateReady {
		t.Fatalf("lookup = (%d, %v)", lookup.Kind(), err)
	}
	operation, err := lookup.Create(context.Background(), artifact)
	if err != nil {
		t.Fatal(err)
	}
	intent, ok := operation.ReceiveIntent()
	if !ok {
		t.Fatal("missing receive intent")
	}
	jobID, err := transfer.NewTransferJobID()
	if err != nil {
		t.Fatal(err)
	}
	job, err := receiver.NewTransferJob(intent, jobID, operation, diagnostics.Sink{})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(context.Background())
	if result.Outcome != transfer.DirectTreeOutcomeSuccess || result.SucceededFiles != 1 {
		t.Fatalf("transfer result = %+v", result)
	}
	if rootRPCs, folderRPCs := verifier.count(fixture.syntheticRoot), verifier.count(fixture.directoryID); rootRPCs != 1 || folderRPCs != 1 {
		t.Fatalf("catalog RPCs after shape+transfer: root=%d folder=%d, want 1 and 1", rootRPCs, folderRPCs)
	}

	// Prefetched root entry is consume-once: a subsequent cursor fetches live.
	deps, err := receiver.TransferDependencies()
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := deps.OpenDirectoryPages(context.Background(), fixture.syntheticRoot, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cursor.Close() }()
	rootPage, ok, err := cursor.Next(context.Background())
	if err != nil || !ok {
		t.Fatalf("subsequent live fetch = (%v, %v)", ok, err)
	}
	if got := verifier.count(fixture.syntheticRoot); got != 2 {
		t.Fatalf("root catalog RPCs after subsequent live open = %d, want 2", got)
	}

	// Generation-aware invalidation preserves matching generations and drops stale ones.
	if _, err := receiver.ResolveOrdinaryOutputShape(
		context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1,
	); err != nil {
		t.Fatal(err)
	}
	rpcAfterShape := verifier.count(fixture.syntheticRoot)
	receiver.InvalidatePrefetchedDirectoryGeneration(catalog.DirectoryID{}, rootPage.Generation())
	receiver.InvalidatePrefetchedDirectoryGeneration(fixture.syntheticRoot, catalog.DirectoryGeneration{})
	receiver.InvalidatePrefetchedDirectoryGeneration(fixture.syntheticRoot, rootPage.Generation())
	receiver.prefetchMu.Lock()
	retainedCount, retainedBytes := len(receiver.prefetchedDirs), receiver.prefetchedBytes
	receiver.prefetchMu.Unlock()
	if retainedCount != 1 || retainedBytes == 0 {
		t.Fatalf("matching generation invalidation cleared prefetch: count=%d bytes=%d", retainedCount, retainedBytes)
	}
	otherGen := rootPage.Generation()
	otherGen[0] ^= 0xff
	receiver.InvalidatePrefetchedDirectoryGeneration(fixture.syntheticRoot, otherGen)
	receiver.prefetchMu.Lock()
	retainedCount, retainedBytes = len(receiver.prefetchedDirs), receiver.prefetchedBytes
	receiver.prefetchMu.Unlock()
	if retainedCount != 0 || retainedBytes != 0 {
		t.Fatalf("stale generation invalidation left prefetch: count=%d bytes=%d", retainedCount, retainedBytes)
	}
	liveAfterInvalidate, err := deps.OpenDirectoryPages(context.Background(), fixture.syntheticRoot, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := liveAfterInvalidate.Next(context.Background()); err != nil || !ok {
		t.Fatalf("live fetch after stale invalidation = (%v, %v)", ok, err)
	}
	_ = liveAfterInvalidate.Close()
	if got := verifier.count(fixture.syntheticRoot); got != rpcAfterShape+1 {
		t.Fatalf("root catalog RPCs after stale invalidation = %d, want %d", got, rpcAfterShape+1)
	}

	// Closing the runtime clears any prefetched cache and fails closed.
	if _, err := receiver.ResolveOrdinaryOutputShape(
		context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1,
	); err != nil {
		t.Fatal(err)
	}
	prefetchedCursor, err := deps.OpenDirectoryPages(context.Background(), fixture.syntheticRoot, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	if err := prefetchedCursor.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prefetchedCursor.Next(context.Background()); err == nil {
		t.Fatal("closed prefetched cursor returned nil error")
	}
	// Invalid/non-terminal pages and closed runtimes must never populate cache.
	receiver.RecordPrefetchedDirectory(catalog.DirectoryID{}, nil)
	receiver.BeginClose()
	if _, ok := receiver.takePrefetchedDirectory(fixture.syntheticRoot); ok {
		t.Fatal("BeginClose retained prefetched directory pages")
	}
}

func newMultiPageVerticalCatalogService(
	t *testing.T,
	fixture *verticalFixture,
	extraSiblings int,
) *catalogflow.AddressedSenderService {
	t.Helper()
	processBudget, _ := catalog.NewBudgetAccount("process", catalog.DefaultProcessBudgetLimits())
	shareBudget, _ := catalog.NewBudgetAccount("share", catalog.DefaultShareBudgetLimits())
	startupBudget, _ := catalog.NewBudgetAccount("startup", catalog.DefaultSessionBudgetLimits())
	store, err := catalog.NewCatalogStore(catalog.StoreConfig{
		ShareInstance: fixture.share,
		ProcessBudget: processBudget, ShareBudget: shareBudget,
		FailureEncoder: catalogflow.CatalogFailureEncoder{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	locator, _ := catalog.NewSourceReference([]byte("object:"))
	identity, _ := catalog.NewSourceIdentity([]byte("selected-directory"))
	selected, err := catalog.NewDirectoryNodeRecord(
		fixture.directoryID, fixture.syntheticRoot, "folder", locator, identity, catalog.ModifiedTime{},
	)
	if err != nil {
		t.Fatal(err)
	}
	rootCommit, err := catalog.NewSyntheticRootCommit(catalog.SyntheticRootCommitSpec{
		ShareInstance: fixture.share, SyntheticRoot: fixture.syntheticRoot,
		Generation: id16[catalog.DirectoryGeneration](6), SelectedRoots: []catalog.NodeRecord{selected},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitSyntheticRoot(context.Background(), rootCommit, startupBudget); err != nil {
		t.Fatal(err)
	}
	sessionBudget, _ := catalog.NewBudgetAccount("catalog-session", catalog.DefaultSessionBudgetLimits())
	scanner := catalog.DirectoryScannerFunc(func(ctx context.Context, request catalog.ScanRequest) (catalog.ScanResult, error) {
		fileLocator, _ := catalog.NewSourceReference([]byte("object:file.bin"))
		fileIdentity, _ := catalog.NewSourceIdentity([]byte("file-object"))
		candidate, _ := catalog.NewVersionCandidate([]byte("file-version"))
		if err := request.Children.Add(ctx, catalog.ScannedChild{
			FileID: fixture.fileID, Name: "file.bin", SourceReference: fileLocator,
			SourceIdentity: fileIdentity, VersionCandidate: candidate, ExpectedSize: uint64(len(fixture.fileData)),
		}); err != nil {
			return catalog.ScanResult{}, err
		}
		for index := range extraSiblings {
			var siblingID catalog.FileID
			siblingID[0] = 0x55
			binary.BigEndian.PutUint32(siblingID[12:], uint32(index+1))
			name := fmt.Sprintf("sibling-%03d.bin", index)
			sibLocator, _ := catalog.NewSourceReference([]byte("object:" + name))
			sibIdentity, _ := catalog.NewSourceIdentity([]byte("sibling-" + name))
			if err := request.Children.Add(ctx, catalog.ScannedChild{
				FileID: siblingID, Name: name, SourceReference: sibLocator,
				SourceIdentity: sibIdentity, VersionCandidate: candidate, ExpectedSize: 1,
			}); err != nil {
				return catalog.ScanResult{}, err
			}
		}
		return catalog.ScanResult{}, nil
	})
	source, err := catalogflow.NewCatalogStoreSource(catalogflow.CatalogStoreSourceConfig{
		ShareInstance: fixture.share, Store: store, SessionBudget: sessionBudget, Scanner: scanner,
	})
	if err != nil {
		t.Fatal(err)
	}
	service, err := catalogflow.NewAddressedSenderService(fixture.share, source)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestResolveShapeAndTransferJobReuseMultiPageDirectoryOnce(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)
	// 1 selected file + 256 siblings produces a 2-page directory (> MaxCatalogPageEntries).
	multiPageService := newMultiPageVerticalCatalogService(t, fixture, catalog.MaxCatalogPageEntries)
	senderCfg := fixture.senderConfig
	senderCfg.Catalog = sendersession.CatalogFactoryFunc(func() (*catalogflow.AddressedSenderService, error) {
		return multiPageService, nil
	})
	senderFactory, err := sendersession.NewFactory(senderCfg)
	if err != nil {
		t.Fatal(err)
	}
	verifier := &countingCatalogVerifier{
		inner: fixture.receiverConfig.CatalogVerifier,
		calls: make(map[catalog.DirectoryID]int),
	}
	receiverCfg := fixture.receiverConfig
	receiverCfg.CatalogVerifier = verifier
	receiverFactory, err := NewFactory(receiverCfg)
	if err != nil {
		t.Fatal(err)
	}
	trackReceiverFactory(receiverFactory)
	sender, receiver := connectVerticalPair(t, senderFactory, receiverFactory)
	defer sender.Close()
	defer receiver.Close()

	rules, err := transfer.NewPathSelectionRules([]string{"folder/file.bin"})
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(
		receiver.Descriptor().ShareInstance(), receiver.Descriptor().SyntheticRoot(), rules,
	)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := receiver.ResolveOrdinaryOutputShape(
		context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1,
	)
	if err != nil || decision.Kind() != ordinaryoutput.ShapeSingleFile {
		t.Fatalf("ResolveOrdinaryOutputShape = (%+v, %v)", decision, err)
	}
	if rootRPCs, folderRPCs := verifier.count(fixture.syntheticRoot), verifier.count(fixture.directoryID); rootRPCs != 1 || folderRPCs != 2 {
		t.Fatalf("catalog RPCs after shape resolution: root=%d folder=%d, want 1 and 2", rootRPCs, folderRPCs)
	}

	artifact, err := transfer.MaterializeOrdinaryOutputShape(decision)
	if err != nil {
		t.Fatal(err)
	}
	runTransfer := func(t *testing.T, target *Runtime) {
		t.Helper()
		outputFixture := testoutputroot.New(t)
		authority, err := osfs.NewOutputAuthority(osfs.OutputConfig{
			RootPath: outputFixture.RootPath, CreateRoot: outputFixture.CreateRoot,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = authority.Close() })
		if err := authority.PrepareDestination(context.Background()); err != nil {
			t.Fatal(err)
		}
		lookup, err := authority.SelectOperation(context.Background(), selection, receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != osfs.OutputLookupCreateReady {
			t.Fatalf("lookup = (%d, %v)", lookup.Kind(), err)
		}
		operation, err := lookup.Create(context.Background(), artifact)
		if err != nil {
			t.Fatal(err)
		}
		intent, ok := operation.ReceiveIntent()
		if !ok {
			t.Fatal("missing receive intent")
		}
		jobID, err := transfer.NewTransferJobID()
		if err != nil {
			t.Fatal(err)
		}
		job, err := target.NewTransferJob(intent, jobID, operation, diagnostics.Sink{})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != transfer.DirectTreeOutcomeSuccess || result.SucceededFiles != 1 {
			t.Fatalf("transfer result = %+v", result)
		}
		written, err := os.ReadFile(filepath.Join(outputFixture.RootPath, "file.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(written, fixture.fileData) {
			t.Fatal("downloaded file content mismatch")
		}
	}

	// First transfer consumes shape-resolution prefetch for both pages and
	// replays from bounded memory without issuing any live catalog RPCs.
	runTransfer(t, receiver)
	if rootRPCs, folderRPCs := verifier.count(fixture.syntheticRoot), verifier.count(fixture.directoryID); rootRPCs != 1 || folderRPCs != 2 {
		t.Fatalf("catalog RPCs after prefetched transfer: root=%d folder=%d, want 1 and 2", rootRPCs, folderRPCs)
	}

	// A fresh session without shape-resolution prefetch still fetches the
	// 2-page directory once (1x2 live RPCs instead of 3x2).
	liveVerifier := &countingCatalogVerifier{
		inner: fixture.receiverConfig.CatalogVerifier,
		calls: make(map[catalog.DirectoryID]int),
	}
	liveReceiverCfg := fixture.receiverConfig
	liveReceiverCfg.CatalogVerifier = liveVerifier
	liveReceiverFactory, err := NewFactory(liveReceiverCfg)
	if err != nil {
		t.Fatal(err)
	}
	trackReceiverFactory(liveReceiverFactory)
	liveSender, liveReceiver := connectVerticalPair(t, senderFactory, liveReceiverFactory)
	defer liveSender.Close()
	defer liveReceiver.Close()

	runTransfer(t, liveReceiver)
	if rootRPCs, folderRPCs := liveVerifier.count(fixture.syntheticRoot), liveVerifier.count(fixture.directoryID); rootRPCs != 1 || folderRPCs != 2 {
		t.Fatalf("catalog RPCs after live transfer: root=%d folder=%d, want 1 and 2", rootRPCs, folderRPCs)
	}
}

func TestOpenDirectoryPagesIsPullOnDemandAndShapeProbeRespectsEntryBudget(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)
	// 1 selected file + 3*MaxCatalogPageEntries siblings yields a 4-page directory.
	multiPageService := newMultiPageVerticalCatalogService(t, fixture, 3*catalog.MaxCatalogPageEntries)
	senderCfg := fixture.senderConfig
	senderCfg.Catalog = sendersession.CatalogFactoryFunc(func() (*catalogflow.AddressedSenderService, error) {
		return multiPageService, nil
	})
	senderFactory, err := sendersession.NewFactory(senderCfg)
	if err != nil {
		t.Fatal(err)
	}
	verifier := &countingCatalogVerifier{
		inner: fixture.receiverConfig.CatalogVerifier,
		calls: make(map[catalog.DirectoryID]int),
	}
	receiverCfg := fixture.receiverConfig
	receiverCfg.CatalogVerifier = verifier
	receiverFactory, err := NewFactory(receiverCfg)
	if err != nil {
		t.Fatal(err)
	}
	trackReceiverFactory(receiverFactory)
	sender, receiver := connectVerticalPair(t, senderFactory, receiverFactory)
	defer sender.Close()
	defer receiver.Close()

	// PageReadOnDemand must be strictly pull-on-demand: reading page 0
	// of a 4-page directory must issue exactly 1 RPC with zero speculative fetches.
	deps, err := receiver.TransferDependencies()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deps.OpenDirectoryPages(context.Background(), fixture.directoryID, catalog.PageReadMode(99)); !errors.Is(err, catalogflow.ErrInvalidRequest) {
		t.Fatalf("invalid PageReadMode err = %v, want ErrInvalidRequest", err)
	}
	cursor, err := deps.OpenDirectoryPages(context.Background(), fixture.directoryID, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	page0, ok, err := cursor.Next(context.Background())
	if err != nil || !ok || page0.PageIndex() != 0 || page0.PageCount() != 4 {
		t.Fatalf("page0 = (idx=%d count=%d ok=%v err=%v)", page0.PageIndex(), page0.PageCount(), ok, err)
	}
	if err := cursor.Close(); err != nil {
		t.Fatal(err)
	}
	if folderRPCs := verifier.count(fixture.directoryID); folderRPCs != 1 {
		t.Fatalf("pull-on-demand OpenDirectoryPages issued %d RPCs after page 0, want 1", folderRPCs)
	}

	// PageReadContinuous walks all 4 pages through the pipelined cursor cleanly.
	continuousCursor, err := deps.OpenDirectoryPages(context.Background(), fixture.directoryID, catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	var continuousPages uint32
	for {
		page, hasPage, nextErr := continuousCursor.Next(context.Background())
		if nextErr != nil {
			t.Fatalf("continuousCursor.Next() error = %v", nextErr)
		}
		if !hasPage {
			break
		}
		if page.PageIndex() != continuousPages || page.PageCount() != 4 {
			t.Fatalf("continuous page = (idx=%d count=%d), want (%d, 4)", page.PageIndex(), page.PageCount(), continuousPages)
		}
		continuousPages++
	}
	if err := continuousCursor.Close(); err != nil {
		t.Fatal(err)
	}
	if continuousPages != 4 {
		t.Fatalf("continuousPages = %d, want 4", continuousPages)
	}

	// ResolveOrdinaryOutputShape with a tight entry budget (100 entries < 256 per page)
	// must stop at page 0 without speculatively fetching pages 1..3 over the wire.
	rules, err := transfer.NewPathSelectionRules([]string{"folder/file.bin"})
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(
		receiver.Descriptor().ShareInstance(), receiver.Descriptor().SyntheticRoot(), rules,
	)
	if err != nil {
		t.Fatal(err)
	}
	tightBudget, ok := ordinaryoutput.NewShapeProbeBudget(32, 128, 100, 8*1024*1024, catalog.MaxPathDepth)
	if !ok {
		t.Fatal("invalid tight shape probe budget")
	}
	beforeFolderRPCs := verifier.count(fixture.directoryID)
	decision, err := receiver.ResolveOrdinaryOutputShape(context.Background(), selection, tightBudget)
	if err != nil || decision.Kind() != ordinaryoutput.ShapeSyntheticSelection || decision.FallbackReason() != ordinaryoutput.ShapeFallbackEntryBudget {
		t.Fatalf("ResolveOrdinaryOutputShape = (kind=%d fallback=%d err=%v)", decision.Kind(), decision.FallbackReason(), err)
	}
	if delta := verifier.count(fixture.directoryID) - beforeFolderRPCs; delta != 1 {
		t.Fatalf("ResolveOrdinaryOutputShape issued %d folder RPCs under tight entry budget, want 1", delta)
	}
}
