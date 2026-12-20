package receiversession

import (
	"context"
	"errors"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/senderauth"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type receiverOperationGate struct {
	entered      chan struct{}
	stopReturned chan struct{}
	release      chan struct{}
	invokeOnce   sync.Once
	releaseOnce  sync.Once
	runtime      *Runtime
}

func TestReceiverRuntimeResolvesOrdinaryOutputShapeThroughClassifiedCatalog(t *testing.T) {
	fixture := newVerticalFixture(t)
	receiverFactory, err := NewFactory(fixture.receiverConfig)
	if err == nil {
		trackReceiverFactory(receiverFactory)
	}
	if err != nil {
		t.Fatal(err)
	}
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, receiverFactory)
	t.Cleanup(func() {
		receiver.Close()
		sender.Close()
		receiverFactory.Close()
	})

	close(fixture.scanGate)
	rules, _ := transfer.NewSelectionRules(true, nil)
	selection, _ := transfer.NewSelectionSpec(fixture.share, fixture.syntheticRoot, rules)
	decision, err := receiver.ResolveOrdinaryOutputShape(
		context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1,
	)
	if err != nil || decision.Kind() != ordinaryoutput.ShapeCompleteDirectory ||
		decision.DirectoryID() != fixture.directoryID || decision.SourcePath() != "folder" {
		t.Fatalf("decision=%+v err=%v", decision, err)
	}
	var nilContext context.Context
	if _, err := receiver.ResolveOrdinaryOutputShape(
		nilContext, selection, ordinaryoutput.DefaultShapeProbeBudgetV1,
	); !errors.Is(err, ordinaryoutput.ErrInvalidShapeResolution) {
		t.Fatalf("nil context err=%v", err)
	}
}

func newReceiverOperationGate() *receiverOperationGate {
	return &receiverOperationGate{
		entered: make(chan struct{}), stopReturned: make(chan struct{}), release: make(chan struct{}),
	}
}

func (gate *receiverOperationGate) blockAndBeginClose() {
	gate.invokeOnce.Do(func() {
		close(gate.entered)
		gate.runtime.BeginClose()
		close(gate.stopReturned)
		<-gate.release
	})
}

func (gate *receiverOperationGate) unblock() {
	gate.releaseOnce.Do(func() { close(gate.release) })
}

type receiverOperationLease struct {
	once     sync.Once
	released chan struct{}
	count    atomic.Int32
}

func newReceiverOperationLease() *receiverOperationLease {
	return &receiverOperationLease{released: make(chan struct{})}
}

func (lease *receiverOperationLease) Release() {
	lease.count.Add(1)
	lease.once.Do(func() { close(lease.released) })
}

type receiverOperationResourceSource struct {
	lease *receiverOperationLease
}

type receiverOperationVerifierFunc func(
	context.Context,
	catalog.ShareInstance,
	catalogflow.ListRequest,
	[]byte,
) (catalogflow.VerifiedObject, error)

func (verify receiverOperationVerifierFunc) Verify(
	ctx context.Context,
	instance catalog.ShareInstance,
	request catalogflow.ListRequest,
	object []byte,
) (catalogflow.VerifiedObject, error) {
	return verify(ctx, instance, request, object)
}

func (source receiverOperationResourceSource) AcquireReceiverRuntimeResources() (
	RuntimeResourceLease,
	error,
) {
	return source.lease, nil
}

func TestReceiverCloseJoinsCatalogProgressObserverBeforeResourceRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newVerticalFixture(t)
		gate := newReceiverOperationGate()
		config := fixture.receiverConfig
		config.CatalogProgress = CatalogScanProgressObserverFunc(func(
			context.Context,
			CatalogScanProgress,
		) error {
			gate.blockAndBeginClose()
			return nil
		})
		exerciseReceiverCatalogCallbackLifecycle(t, fixture, config, gate)
	})
}

type receiverOperationBlockLane struct{}

func (receiverOperationBlockLane) FetchBlock(
	context.Context,
	transferlanes.Demand, func(uint64),
) (records.BlockRecord, error) {
	return records.BlockRecord{}, errors.New("unexpected receiver operation block fetch")
}

func TestReceiverBeginCloseFreezesCachedBlocksAndLaneMutationBeforeJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newVerticalFixture(t)
		gate := newReceiverOperationGate()
		config := fixture.receiverConfig
		config.CatalogProgress = CatalogScanProgressObserverFunc(func(
			context.Context,
			CatalogScanProgress,
		) error {
			gate.blockAndBeginClose()
			return nil
		})
		receiverFactory, err := NewFactory(config)
		if err == nil {
			trackReceiverFactory(receiverFactory)
		}
		if err != nil {
			t.Fatal(err)
		}
		sender, receiver := connectVerticalPair(t, fixture.senderFactory, receiverFactory)
		gate.runtime = receiver
		t.Cleanup(func() {
			gate.unblock()
			receiver.Close()
			sender.Close()
			receiverFactory.Close()
		})

		opened, err := receiver.OpenRevision(context.Background(), fixture.fileID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := receiver.BlockBroker().GetBlock(
			context.Background(), opened.LeaseID, opened.Descriptor, 0,
		); err != nil {
			t.Fatal(err)
		}
		if receiver.BlockBroker().UsedBytes() == 0 {
			t.Fatal("block broker did not retain the pre-close plaintext probe")
		}

		loadDone := make(chan error, 1)
		go func() {
			_, loadErr := receiver.Catalog().LoadDirectory(context.Background(), fixture.directoryID)
			loadDone <- loadErr
		}()
		<-fixture.scanStarted
		close(fixture.scanGate)
		<-gate.entered
		select {
		case <-gate.stopReturned:
		case <-time.After(time.Second):
			t.Fatal("catalog callback deadlocked while freezing receiver components")
		}

		closeDone := make(chan struct{})
		go func() {
			receiver.Close()
			close(closeDone)
		}()
		synctest.Wait()
		select {
		case <-closeDone:
			t.Fatal("receiver Close crossed the gated catalog callback")
		default:
		}
		if _, err := receiver.BlockBroker().GetBlock(
			context.Background(), opened.LeaseID, opened.Descriptor, 0,
		); !errors.Is(err, transfer.ErrBrokerClosed) {
			t.Fatalf("cached block remained readable after BeginClose: %v", err)
		}
		if receiver.BlockBroker().UsedBytes() != 0 {
			t.Fatalf("BeginClose retained %d plaintext bytes", receiver.BlockBroker().UsedBytes())
		}
		if err := receiver.LaneSet().Add(
			transferlanes.Identity{ID: 99, Epoch: 1}, transferlanes.RouteRelay, receiverOperationBlockLane{},
		); !errors.Is(err, transferlanes.ErrClosed) {
			t.Fatalf("lane mutation admitted after BeginClose: %v", err)
		}

		gate.unblock()
		synctest.Wait()
		if loadErr := <-loadDone; !errors.Is(loadErr, catalogflow.ErrClientClosed) {
			t.Fatalf("catalog load after close = %v", loadErr)
		}
		<-closeDone
	})
}

func TestReceiverTransferDependenciesPromoteClosedRuntimeToSessionFailure(t *testing.T) {
	fixture := newVerticalFixture(t)
	receiverFactory, err := NewFactory(fixture.receiverConfig)
	if err == nil {
		trackReceiverFactory(receiverFactory)
	}
	if err != nil {
		t.Fatal(err)
	}
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, receiverFactory)
	t.Cleanup(func() {
		receiver.Close()
		sender.Close()
		receiverFactory.Close()
	})

	opened, err := (receiverTransferDependencies{runtime: receiver}).OpenRevision(context.Background(), fixture.fileID)
	if err != nil {
		t.Fatal(err)
	}
	dependencies := receiverTransferDependencies{runtime: receiver}
	if cursor, liveCatalogErr := dependencies.OpenDirectoryPages(
		context.Background(), catalog.DirectoryID{}, catalog.PageReadOnDemand,
	); cursor != nil || liveCatalogErr == nil || isSessionTerminalBoundaryForTest(liveCatalogErr) {
		if cursor != nil {
			_ = cursor.Close()
		}
		t.Fatalf("live catalog validation cursor=%v err=%v", cursor, liveCatalogErr)
	}
	if err := dependencies.ReadRange(
		context.Background(), opened.Handle, opened.Descriptor,
		content.Range{Offset: 0, End: 1}, nil,
	); err == nil || isSessionTerminalBoundaryForTest(err) {
		t.Fatalf("live range validation error was promoted to session failure: %v", err)
	}

	receiver.BeginClose()
	receiver.WaitClosed()

	cursor, catalogErr := dependencies.OpenDirectoryPages(
		context.Background(), fixture.directoryID, catalog.PageReadOnDemand,
	)
	if cursor != nil {
		_ = cursor.Close()
		t.Fatal("closed catalog dependency unexpectedly returned an open cursor")
	}
	assertReceiverTransferSessionFailure(t, "catalog", catalogErr, catalogflow.ErrClientClosed)
	_, revisionErr := dependencies.OpenRevision(context.Background(), fixture.fileID)
	assertReceiverTransferSessionFailure(t, "revision open", revisionErr, session.ErrRuntimeClosed)
	releaseErr := dependencies.ReleaseRevision(context.Background(), opened.Handle)
	assertReceiverTransferSessionFailure(t, "revision release", releaseErr, session.ErrRuntimeClosed)
	blockErr := dependencies.ReadRange(
		context.Background(), opened.Handle, opened.Descriptor,
		content.Range{Offset: 0, End: 1},
		transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil }),
	)
	assertReceiverTransferSessionFailure(t, "block range", blockErr, transfer.ErrBrokerClosed)
}

func TestReceiverBeginCloseClassifiesInFlightCatalogCursorNextAsSessionTerminal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      catalog.PageReadMode
		stopIndex uint32
	}{
		{name: "direct page 0", mode: catalog.PageReadOnDemand, stopIndex: 0},
		{name: "pipelined page 1", mode: catalog.PageReadContinuous, stopIndex: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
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

				blocked := make(chan struct{})
				var blockedOnce sync.Once
				delegate := fixture.receiverConfig.CatalogVerifier
				receiverCfg := fixture.receiverConfig
				receiverCfg.CatalogVerifier = receiverOperationVerifierFunc(func(
					ctx context.Context,
					instance catalog.ShareInstance,
					request catalogflow.ListRequest,
					object []byte,
				) (catalogflow.VerifiedObject, error) {
					if request.DirectoryID() == fixture.directoryID && request.PageIndex() == tc.stopIndex {
						blockedOnce.Do(func() { close(blocked) })
						<-ctx.Done()
						return catalogflow.VerifiedObject{}, ctx.Err()
					}
					return delegate.Verify(ctx, instance, request, object)
				})
				receiverFactory, err := NewFactory(receiverCfg)
				if err != nil {
					t.Fatal(err)
				}
				trackReceiverFactory(receiverFactory)
				sender, receiver := connectVerticalPair(t, senderFactory, receiverFactory)
				t.Cleanup(func() {
					receiver.Close()
					sender.Close()
					receiverFactory.Close()
				})

				deps, err := receiver.TransferDependencies()
				if err != nil {
					t.Fatal(err)
				}
				cursor, err := deps.OpenDirectoryPages(context.Background(), fixture.directoryID, tc.mode)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = cursor.Close() }()

				for index := uint32(0); index < tc.stopIndex; index++ {
					if _, ok, nextErr := cursor.Next(context.Background()); nextErr != nil || !ok {
						t.Fatalf("page %d = (%v, %v)", index, ok, nextErr)
					}
				}

				nextDone := make(chan error, 1)
				go func() {
					_, _, nextErr := cursor.Next(context.Background())
					nextDone <- nextErr
				}()
				<-blocked
				synctest.Wait()

				receiver.BeginClose()
				synctest.Wait()

				nextErr := <-nextDone
				assertReceiverTransferSessionFailure(t, tc.name, nextErr, catalogflow.ErrClientClosed)
				if errors.Is(nextErr, context.Canceled) {
					t.Fatalf("%s leaked bare context.Canceled: %v", tc.name, nextErr)
				}
			})
		})
	}
}

func assertReceiverTransferSessionFailure(t *testing.T, name string, err, componentErr error) {
	t.Helper()
	if !errors.Is(err, componentErr) || !errors.Is(err, session.ErrRuntimeClosed) ||
		!isSessionTerminalBoundaryForTest(err) {
		t.Fatalf("closed %s error = %v, want component, runtime-closed, and session-failure identities", name, err)
	}
}

func TestReceiverCloseJoinsCatalogVerifierBeforeResourceRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newVerticalFixture(t)
		gate := newReceiverOperationGate()
		config := fixture.receiverConfig
		delegate := config.CatalogVerifier
		config.CatalogVerifier = receiverOperationVerifierFunc(func(
			ctx context.Context,
			instance catalog.ShareInstance,
			request catalogflow.ListRequest,
			object []byte,
		) (catalogflow.VerifiedObject, error) {
			gate.blockAndBeginClose()
			return delegate.Verify(ctx, instance, request, object)
		})
		exerciseReceiverCatalogCallbackLifecycle(t, fixture, config, gate)
	})
}

func exerciseReceiverCatalogCallbackLifecycle(
	t *testing.T,
	fixture *verticalFixture,
	config FactoryConfig,
	gate *receiverOperationGate,
) {
	t.Helper()
	resourceLease := newReceiverOperationLease()
	config.RuntimeResources = receiverOperationResourceSource{lease: resourceLease}
	receiverFactory, err := NewFactory(config)
	if err == nil {
		trackReceiverFactory(receiverFactory)
	}
	if err != nil {
		t.Fatal(err)
	}
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, receiverFactory)
	retainedSender := receiver.sender
	gate.runtime = receiver
	t.Cleanup(func() {
		gate.unblock()
		receiver.Close()
		sender.Close()
		receiverFactory.Close()
	})

	loadDone := make(chan error, 1)
	go func() {
		_, loadErr := receiver.Catalog().LoadDirectory(context.Background(), fixture.directoryID)
		loadDone <- loadErr
	}()
	<-fixture.scanStarted
	close(fixture.scanGate)
	<-gate.entered
	select {
	case <-gate.stopReturned:
	case <-time.After(time.Second):
		t.Fatal("catalog callback deadlocked while beginning receiver close")
	}

	closeDone := make(chan struct{})
	go func() {
		receiver.Close()
		close(closeDone)
	}()
	synctest.Wait()
	assertReceiverOperationStillOwned(t, receiver, resourceLease, closeDone)
	if _, loadErr := receiver.Catalog().LoadDirectory(
		context.Background(),
		fixture.directoryID,
	); !errors.Is(loadErr, catalogflow.ErrClientClosed) {
		t.Fatalf("catalog load admitted after BeginClose: %v", loadErr)
	}

	gate.unblock()
	synctest.Wait()
	if loadErr := <-loadDone; !errors.Is(loadErr, catalogflow.ErrClientClosed) {
		t.Fatalf("catalog load after close = %v", loadErr)
	}
	<-resourceLease.released
	assertReceiverBorrowedGraphReleased(t, receiver, retainedSender)
	<-closeDone
	if resourceLease.count.Load() != 1 {
		t.Fatalf("receiver resource releases = %d, want 1", resourceLease.count.Load())
	}
}

type gatedRevisionOpener struct {
	RecordDecoder
	gate  *receiverOperationGate
	calls atomic.Int32
}

func (opener *gatedRevisionOpener) DecodeRevision(
	fileID catalog.FileID,
	chunkSize uint32,
	object []byte,
) (content.FileRevisionDescriptor, error) {
	opener.calls.Add(1)
	opener.gate.blockAndBeginClose()
	return opener.RecordDecoder.DecodeRevision(fileID, chunkSize, object)
}

func (opener *gatedRevisionOpener) DecodeBlockOwned(
	descriptor content.FileRevisionDescriptor,
	index uint64,
	object []byte,
) (records.BlockRecord, error) {
	return opener.RecordDecoder.DecodeBlockOwned(descriptor, index, object)
}

func TestReceiverCloseJoinsRevisionOpenerBeforeResourceRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newVerticalFixture(t)
		gate := newReceiverOperationGate()
		resourceLease := newReceiverOperationLease()
		config := fixture.receiverConfig
		opener := &gatedRevisionOpener{RecordDecoder: config.RecordDecoder, gate: gate}
		config.RecordDecoder = opener
		config.RuntimeResources = receiverOperationResourceSource{lease: resourceLease}
		receiverFactory, err := NewFactory(config)
		if err == nil {
			trackReceiverFactory(receiverFactory)
		}
		if err != nil {
			t.Fatal(err)
		}
		sender, receiver := connectVerticalPair(t, fixture.senderFactory, receiverFactory)
		retainedSender := receiver.sender
		gate.runtime = receiver
		t.Cleanup(func() {
			gate.unblock()
			receiver.Close()
			sender.Close()
			receiverFactory.Close()
		})

		openDone := make(chan error, 1)
		go func() {
			_, openErr := receiver.OpenRevision(context.Background(), fixture.fileID)
			openDone <- openErr
		}()
		<-gate.entered
		select {
		case <-gate.stopReturned:
		case <-time.After(time.Second):
			t.Fatal("revision opener deadlocked while beginning receiver close")
		}

		closeDone := make(chan struct{})
		go func() {
			receiver.Close()
			close(closeDone)
		}()
		synctest.Wait()
		assertReceiverOperationStillOwned(t, receiver, resourceLease, closeDone)
		if _, openErr := receiver.OpenRevision(
			context.Background(),
			fixture.fileID,
		); !errors.Is(openErr, session.ErrRuntimeClosed) {
			t.Fatalf("revision open admitted after BeginClose: %v", openErr)
		}
		if opener.calls.Load() != 1 {
			t.Fatalf("closed receiver invoked revision opener %d times", opener.calls.Load())
		}
		if releaseErr := receiver.ReleaseRevision(
			context.Background(),
			fixture.contentStore.lease.ID(),
		); !errors.Is(releaseErr, session.ErrRuntimeClosed) {
			t.Fatalf("revision release admitted after BeginClose: %v", releaseErr)
		}

		gate.unblock()
		synctest.Wait()
		if openErr := <-openDone; !errors.Is(openErr, session.ErrRuntimeClosed) {
			t.Fatalf("in-flight revision open after close = %v", openErr)
		}
		<-resourceLease.released
		assertReceiverBorrowedGraphReleased(t, receiver, retainedSender)
		<-closeDone
		if resourceLease.count.Load() != 1 {
			t.Fatalf("receiver resource releases = %d, want 1", resourceLease.count.Load())
		}
	})
}

func assertReceiverBorrowedGraphReleased(
	t *testing.T,
	receiver *Runtime,
	retainedSender *senderauth.Verifier,
) {
	t.Helper()
	receiver.revisions.mu.Lock()
	retainedRevisionGraph := receiver.revisions.rpc != nil || receiver.revisions.decoder != nil ||
		receiver.revisions.after != nil || receiver.revisions.ctx != nil ||
		receiver.revisions.cancel != nil || receiver.revisions.leases != nil
	revisionsClosed := receiver.revisions.closed
	receiver.revisions.mu.Unlock()
	if !revisionsClosed || retainedRevisionGraph {
		t.Fatalf(
			"closed revision client retained borrowed graph: closed=%v retained=%v",
			revisionsClosed,
			retainedRevisionGraph,
		)
	}
	if receiver.decoder != nil || receiver.semantic != nil || receiver.sender != nil {
		t.Fatal("closed receiver runtime retained opener, semantic validator, or public-key aliases")
	}
	if !retainedSender.Valid() {
		t.Fatal("receiver teardown invalidated the shared sender verifier")
	}
	if _, err := receiver.OpenRevision(
		context.Background(), catalog.FileID{},
	); !errors.Is(err, session.ErrRuntimeClosed) {
		t.Fatalf("post-close revision open error = %v", err)
	}
	if err := receiver.ReleaseRevision(
		context.Background(), content.LeaseID{},
	); !errors.Is(err, session.ErrRuntimeClosed) {
		t.Fatalf("post-close revision release error = %v", err)
	}
}

func assertReceiverOperationStillOwned(
	t *testing.T,
	receiver *Runtime,
	resourceLease *receiverOperationLease,
	closeDone <-chan struct{},
) {
	t.Helper()
	for name, done := range map[string]<-chan struct{}{
		"runtime Done":     receiver.Done(),
		"Close":            closeDone,
		"resource release": resourceLease.released,
	} {
		select {
		case <-done:
			t.Fatalf("%s completed while a callback still borrowed receiver resources", name)
		default:
		}
	}
	if resourceLease.count.Load() != 0 {
		t.Fatalf("receiver released resources %d times before callback exit", resourceLease.count.Load())
	}
}
