package receivercontinuation

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/session/contentflow"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/internal/testoutputroot"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/protocolsession"

	receiversession "github.com/windshare/windshare/core/session/receiversession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/core/transfer/revisionwait"
	"github.com/windshare/windshare/osfs"
)

type fixture struct {
	t        *testing.T
	sender   *liveshare.PreparedSender
	factory  *sendersession.Factory
	filename string
	payload  []byte
}

func newFixture(t *testing.T, directory ...bool) *fixture {
	t.Helper()
	return newFixtureWithSource(t, len(directory) != 0 && directory[0], nil)
}

func newFixtureWithSource(t *testing.T, directory bool, wrap func(liveshare.FileSource) liveshare.FileSource) *fixture {
	t.Helper()
	pool, err := content.NewHandlePool(content.DefaultHandlePoolConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	filename := filepath.Join(t.TempDir(), "source.bin")
	payload := bytes.Repeat([]byte("authenticated continuation"), 2000)
	if err = os.WriteFile(filename, payload, 0600); err != nil {
		t.Fatal(err)
	}
	source := filename
	if directory {
		source = filepath.Dir(filename)
	}
	config := sourceBoundarySenderConfig([]string{source}, liveshare.SenderConfig{
		Relays: []string{"ws://local.invalid"}, ChunkSize: catalog.MinChunkSize, RevisionCapacity: pool,
	})
	if wrap != nil {
		factory := config.Source
		config.Source = liveshare.FileSourceFactoryFunc(func(ctx context.Context, request liveshare.FileSourceContext) (liveshare.FileSource, error) {
			opened, err := factory.OpenFileSource(ctx, request)
			if err != nil {
				return opened, err
			}
			return wrap(opened), nil
		})
	}
	sender, err := liveshare.PrepareSender(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sender.Close(); err != nil {
			t.Error(err)
		}
	})
	factory, err := sender.NewRuntimeFactory(liveshare.RuntimeFactoryConfig{TerminalConnectivity: terminal{}, PeerHandlers: sendersession.PeerHandlerFactoryFunc(func(sendersession.PeerSession) (sendersession.PeerHandler, error) { return peer{}, nil })})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, sender: sender, factory: factory, filename: filename, payload: payload}
}
func (f *fixture) connect() (*receiversession.Runtime, *pipeChannel) {
	f.t.Helper()
	a, b := newPipe()
	return f.connectChannels(a, b), b
}

func (f *fixture) connectChannels(senderChannel framechannel.Channel, receiverChannel *pipeChannel) *receiversession.Runtime {
	f.t.Helper()
	prepared, err := liveshare.PrepareReceiver(liveshare.ReceiverConfig{Capacity: testReceiveCapacity(f.t), Capability: f.sender.Capability(), DescriptorObject: f.sender.Registration().Descriptor})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(prepared.Close)
	accepted := make(chan error, 1)
	go func() {
		senderRuntime, err := f.factory.Accept(context.Background(), senderChannel)
		receiverChannel.sender = senderRuntime
		accepted <- err
	}()
	runtime, err := prepared.Connect(context.Background(), receiverChannel, transferlanes.RouteRelay)
	if err != nil {
		f.t.Fatal(err)
	}
	if err = <-accepted; err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(runtime.Close)
	return runtime
}

func readDirectoryEntries(
	t *testing.T,
	ctx context.Context,
	reader transfer.CatalogReader,
	directory catalog.DirectoryID,
) []catalog.Entry {
	t.Helper()
	cursor, err := reader.OpenDirectoryPages(ctx, directory, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cursor.Close() }()
	var entries []catalog.Entry
	for {
		page, ok, err := cursor.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return entries
		}
		entries = append(entries, page.Entries()...)
	}
}

type terminal struct{}

func (terminal) StopRecovery()                 {}
func (terminal) Cleanup(context.Context) error { return nil }
func (terminal) Stop(context.Context) error    { return nil }

type peer struct{}

func (peer) HandleMessage(context.Context, protocolsession.Operation, protocolsession.Message) error {
	return nil
}
func (peer) Cancel(context.Context, protocolsession.Operation) error {
	return nil
}
func (peer) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}
func (peer) Run(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
func (peer) Close()                        {}

type pipe struct {
	mu     sync.Mutex
	closed bool
	inbox  [2]chan framechannel.Frame
}
type pipeChannel struct {
	pipe   *pipe
	index  int
	sender *sendersession.Runtime
}

func newPipe() (*pipeChannel, *pipeChannel) {
	p := &pipe{inbox: [2]chan framechannel.Frame{make(chan framechannel.Frame, 2048), make(chan framechannel.Frame, 2048)}}
	return &pipeChannel{pipe: p}, &pipeChannel{pipe: p, index: 1}
}
func (c *pipeChannel) Send(ctx context.Context, f framechannel.Frame) error {
	c.pipe.mu.Lock()
	defer c.pipe.mu.Unlock()
	if c.pipe.closed {
		// The pipe lock proves retirement won before transport ownership; raw
		// errors would incorrectly model an accepted send with unknown delivery.
		return framechannel.RetireSend(io.ErrClosedPipe)
	}
	select {
	case <-ctx.Done():
		return framechannel.RejectSend(ctx.Err())
	case c.pipe.inbox[1-c.index] <- bytes.Clone(f):
		return nil
	}
}
func (c *pipeChannel) SendTerminal(ctx context.Context, f framechannel.Frame) error {
	return c.Send(ctx, f)
}
func (c *pipeChannel) Recv() <-chan framechannel.Frame { return c.pipe.inbox[c.index] }
func (c *pipeChannel) State() framechannel.ChannelState {
	c.pipe.mu.Lock()
	defer c.pipe.mu.Unlock()
	if c.pipe.closed {
		return framechannel.Closed
	}
	return framechannel.Open
}
func (c *pipeChannel) Close() error {
	c.pipe.mu.Lock()
	defer c.pipe.mu.Unlock()
	if !c.pipe.closed {
		c.pipe.closed = true
		close(c.pipe.inbox[0])
		close(c.pipe.inbox[1])
	}
	return nil
}

func TestTransferKeepsOutputAndConfirmedProgressAcrossFreshSession(t *testing.T) {
	f := newFixture(t)
	runtime, channel := f.connect()
	var replacements atomic.Int32
	continuation, err := New(context.Background(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		replacements.Add(1)
		next, _ := f.connect()
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer continuation.Close()
	out := testoutputroot.New(t)
	output, err := osfs.NewOutputAuthority(osfs.OutputConfig{RootPath: out.RootPath, CreateRoot: out.CreateRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	if err := output.PrepareDestination(context.Background()); err != nil {
		t.Fatal(err)
	}
	rules, _ := transfer.NewSelectionRules(true, nil)
	selection, err := transfer.NewSelectionSpec(runtime.Descriptor().ShareInstance(), runtime.Descriptor().SyntheticRoot(), rules)
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := output.SelectOperation(context.Background(), selection, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != osfs.OutputLookupCreateReady {
		t.Fatalf("lookup = (%d, %v)", lookup.Kind(), err)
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
		t.Fatal("missing reservation")
	}
	id, _ := transfer.NewTransferJobID()
	var job *transfer.TransferJob
	var reads []content.Range
	reader := observedContinuationReader{Session: continuation, read: func(ctx context.Context, lease transfer.RevisionHandle, descriptor content.FileRevisionDescriptor, requested content.Range, sink transfer.RangeSink) error {
		// The worker can start before discovery closes. Sample discovery first
		// because it can finish between these snapshots, but cannot reopen.
		discovery := job.Progress().Discovery
		demand := continuation.Runtime().LaneSet().SchedulingDemand()
		if want := uint64(len(f.payload)) - requested.Offset; demand.RemainingBytes != want {
			t.Errorf("offset %d, discovery %s: remaining = %d, want %d", requested.Offset, discovery.DiagnosticName(), demand.RemainingBytes, want)
		}
		if discovery == transfer.DiscoveryComplete && !demand.RemainingKnown {
			t.Errorf("offset %d: remaining work unknown after discovery completed: %+v", requested.Offset, demand)
		}
		reads = append(reads, requested)
		err := continuation.ReadRange(ctx, lease, descriptor, requested, sink)
		if len(reads) == 1 && err == nil {
			_ = channel.Close()
			<-runtime.Done()
		}
		return err
	}}
	liveOutput := &singleOpenMaterializer{materializer: operation}
	job, err = transfer.NewTransferJob(transfer.TransferJobConfig{
		ReceiveIntent: intent, JobID: id, Session: continuation,
		Catalog: continuation, Revisions: continuation, Blocks: reader, Materializer: liveOutput,
		RevisionWait: &revisionwait.Config{WatchSession: continuation.WaitSessionChange},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Native checkpoint and publication latency is not part of the continuation
	// contract. The package test timeout still bounds a stalled transfer.
	result := job.Run(t.Context())
	if result.Outcome != transfer.DirectTreeOutcomeSuccess {
		t.Fatalf("outcome=%v cause=%v settlement=%v reads=%v replacements=%d", result.Outcome, result.TerminationCause, result.SettlementFailure, reads, replacements.Load())
	}
	if replacements.Load() != 1 || len(reads) < 2 || reads[1].Offset != reads[0].End {
		t.Fatalf("replacement=%d ranges=%v", replacements.Load(), reads)
	}
	if continuation.Runtime().ProtocolSessionID().Equal(runtime.ProtocolSessionID()) {
		t.Fatal("retired session revived")
	}
	destination, _ := intent.MaterializationPlan().DestinationReservation()
	written, err := os.ReadFile(filepath.Join(out.RootPath, destination.PhysicalName(), "source.bin"))
	if err != nil || !bytes.Equal(written, f.payload) {
		t.Fatalf("output=%d err=%v", len(written), err)
	}
	if len(continuation.leases) != 0 {
		t.Fatal("fresh leases not released")
	}
	if demand := continuation.Runtime().LaneSet().SchedulingDemand(); demand.RemainingKnown || demand.OutputBytes+runtime.LaneSet().SchedulingDemand().OutputBytes != uint64(len(f.payload)) {
		t.Fatalf("completed job retained demand or lost materialized output: %+v", demand)
	}
	if liveOutput.opens != 1 || liveOutput.session.starts != 1 {
		t.Fatalf("output reopened: roots=%d files=%d", liveOutput.opens, liveOutput.session.starts)
	}
}

func openContinuationTransferOperation(
	t *testing.T,
	runtime *receiversession.Runtime,
) (string, transfer.ReceiveIntent, transfer.DirectTreeMaterializer) {
	t.Helper()
	out := testoutputroot.New(t)
	output, err := osfs.NewOutputAuthority(osfs.OutputConfig{RootPath: out.RootPath, CreateRoot: out.CreateRoot})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	if err := output.PrepareDestination(t.Context()); err != nil {
		t.Fatal(err)
	}
	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(runtime.Descriptor().ShareInstance(), runtime.Descriptor().SyntheticRoot(), rules)
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := output.SelectOperation(t.Context(), selection, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != osfs.OutputLookupCreateReady {
		t.Fatalf("lookup = (%d, %v)", lookup.Kind(), err)
	}
	artifact, err := receivecontract.NewResultRootDirectoryTree(receivecontract.NewSyntheticSelectionResultRoot())
	if err != nil {
		t.Fatal(err)
	}
	operation, err := lookup.Create(t.Context(), artifact)
	if err != nil {
		t.Fatal(err)
	}
	intent, ok := operation.ReceiveIntent()
	if !ok {
		t.Fatal("missing reservation")
	}
	return out.RootPath, intent, operation
}

func TestTransferJobRecoversWhenPathRetirementRacesRangeWrite(t *testing.T) {
	f := newFixture(t)
	runtime, channel := f.connect()
	var replacements atomic.Int32
	continuation, err := New(t.Context(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		replacements.Add(1)
		next, _ := f.connect()
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer continuation.Close()
	rootPath, intent, operation := openContinuationTransferOperation(t, runtime)
	id, err := transfer.NewTransferJobID()
	if err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	var retired atomic.Bool
	reader := observedContinuationReader{Session: continuation, read: func(ctx context.Context, lease transfer.RevisionHandle, descriptor content.FileRevisionDescriptor, requested content.Range, sink transfer.RangeSink) error {
		intercept := transfer.RangeSinkFunc(func(writeCtx context.Context, offset uint64, data content.Plaintext) error {
			if writes.Add(1) == 2 && retired.CompareAndSwap(false, true) {
				// Force runtime lifetime cancellation to race the atomic sink write
				// without deadlocking on broker.Close's reader WaitGroup.
				_ = channel.Close()
				<-writeCtx.Done()
			}
			return sink.WriteRange(writeCtx, offset, data)
		})
		return continuation.ReadRange(ctx, lease, descriptor, requested, intercept)
	}}
	job, err := transfer.NewTransferJob(transfer.TransferJobConfig{
		ReceiveIntent: intent, JobID: id, Session: continuation,
		Catalog: continuation, Revisions: continuation, Blocks: reader, Materializer: operation,
		RevisionWait: &revisionwait.Config{WatchSession: continuation.WaitSessionChange},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(t.Context())
	if result.Outcome != transfer.DirectTreeOutcomeSuccess || result.TerminationCause != nil || result.TerminationInterruption != 0 {
		t.Fatalf("mid-write replacement outcome=%v fault=%v interruption=%v cause=%v",
			result.Outcome, result.TerminationFault, result.TerminationInterruption, result.TerminationCause)
	}
	if !retired.Load() || replacements.Load() != 1 {
		t.Fatalf("retired=%v replacements=%d, want true and 1", retired.Load(), replacements.Load())
	}
	destination, _ := intent.MaterializationPlan().DestinationReservation()
	written, err := os.ReadFile(filepath.Join(rootPath, destination.PhysicalName(), "source.bin"))
	if err != nil || !bytes.Equal(written, f.payload) {
		t.Fatalf("output len=%d err=%v, want %d", len(written), err, len(f.payload))
	}
}

func TestTransferJobPreservesProtocolFaultWhenSessionRejectRacesRangeWrite(t *testing.T) {
	f := newFixture(t)
	runtime, _ := f.connect()
	var replacements atomic.Int32
	continuation, err := New(t.Context(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		replacements.Add(1)
		next, _ := f.connect()
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer continuation.Close()
	_, intent, operation := openContinuationTransferOperation(t, runtime)
	id, err := transfer.NewTransferJobID()
	if err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	var rejected atomic.Bool
	reader := observedContinuationReader{Session: continuation, read: func(ctx context.Context, lease transfer.RevisionHandle, descriptor content.FileRevisionDescriptor, requested content.Range, sink transfer.RangeSink) error {
		intercept := transfer.RangeSinkFunc(func(writeCtx context.Context, offset uint64, data content.Plaintext) error {
			if writes.Add(1) == 2 && rejected.CompareAndSwap(false, true) {
				runtime.RejectShareIdentity(errors.New("contradictory share identity"))
				<-writeCtx.Done()
			}
			return sink.WriteRange(writeCtx, offset, data)
		})
		return continuation.ReadRange(ctx, lease, descriptor, requested, intercept)
	}}
	job, err := transfer.NewTransferJob(transfer.TransferJobConfig{
		ReceiveIntent: intent, JobID: id, Session: continuation,
		Catalog: continuation, Revisions: continuation, Blocks: reader, Materializer: operation,
		RevisionWait: &revisionwait.Config{WatchSession: continuation.WaitSessionChange},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(t.Context())
	wantFault, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
	if err != nil {
		t.Fatal(err)
	}
	if !rejected.Load() || replacements.Load() != 0 {
		t.Fatalf("rejected=%v replacements=%d, want true and 0", rejected.Load(), replacements.Load())
	}
	if result.Outcome != transfer.DirectTreeOutcomePaused || result.TerminationInterruption != 0 || result.TerminationFault != wantFault {
		t.Fatalf("protocol reject during write outcome=%v fault=%v interruption=%v cause=%v; want paused, %v, none",
			result.Outcome, result.TerminationFault, result.TerminationInterruption, result.TerminationCause, wantFault)
	}
	if len(result.Files) != 1 || result.Files[0].Fault != wantFault || result.Files[0].Interruption != 0 {
		t.Fatalf("protocol reject file=%+v, want fault %v without interruption", result.Files, wantFault)
	}
}

// This consumer deliberately exposes no operation-reopen API and advertises no
// crash durability. A network generation must not demand either capability.
type singleOpenMaterializer struct {
	materializer transfer.DirectTreeMaterializer
	opens        int
	session      *singleFileSession
}

func (m *singleOpenMaterializer) OpenDirectTree(ctx context.Context, intent transfer.ReceiveIntent) (transfer.DirectTreeSession, error) {
	m.opens++
	if m.opens != 1 {
		return nil, errors.New("live output cannot reopen")
	}
	output, err := m.materializer.OpenDirectTree(ctx, intent)
	if err != nil {
		return nil, err
	}
	m.session = &singleFileSession{DirectTreeSession: output}
	return m.session, nil
}

type singleFileSession struct {
	transfer.DirectTreeSession
	starts int
}

func (s *singleFileSession) Capabilities() transfer.DirectTreeCapabilities {
	capabilities := s.DirectTreeSession.Capabilities()
	capabilities.Durability = 0
	return capabilities
}
func (s *singleFileSession) BeginFile(ctx context.Context, file transfer.MaterializationFile) (transfer.FileStart, error) {
	s.starts++
	if s.starts != 1 {
		return transfer.FileStart{}, errors.New("live file cannot reopen")
	}
	start, err := s.DirectTreeSession.BeginFile(ctx, file)
	if err != nil {
		return transfer.FileStart{}, err
	}
	transaction, initial, ok := start.Transaction()
	if !ok {
		return transfer.FileStart{}, errors.New("expected fresh file")
	}
	initial, err = transfer.AcknowledgeTransientWrite(transaction.Binding(), initial.CheckpointGeneration())
	if err != nil {
		return transfer.FileStart{}, err
	}
	return transfer.NewFileTransactionStart(&transientFileTransaction{FileTransaction: transaction}, initial)
}

type transientFileTransaction struct{ transfer.FileTransaction }

func (f *transientFileTransaction) Checkpoint(ctx context.Context) (transfer.VerifiedRanges, error) {
	checkpoint, err := f.FileTransaction.Checkpoint(ctx)
	if err != nil {
		return transfer.VerifiedRanges{}, err
	}
	return transfer.AcknowledgeTransientWrite(f.Binding(), checkpoint.CheckpointGeneration())
}
func (f *transientFileTransaction) Commit(ctx context.Context) (transfer.FileSettlement, error) {
	if _, err := f.FileTransaction.Commit(ctx); err != nil {
		return transfer.FileSettlement{}, err
	}
	return transfer.NewTransientPublishedFileSettlement(f.Binding())
}

type rangeReaderFunc func(context.Context, transfer.RevisionHandle, content.FileRevisionDescriptor, content.Range, transfer.RangeSink) error

type observedContinuationReader struct {
	*Session
	read rangeReaderFunc
}

func (r observedContinuationReader) ReadRange(ctx context.Context, lease transfer.RevisionHandle, descriptor content.FileRevisionDescriptor, requested content.Range, sink transfer.RangeSink) error {
	return r.read(ctx, lease, descriptor, requested, sink)
}

func (f rangeReaderFunc) ReadRange(ctx context.Context, l transfer.RevisionHandle, d content.FileRevisionDescriptor, r content.Range, s transfer.RangeSink) error {
	return f(ctx, l, d, r, s)
}

func TestContinuationRequiresWinningNetworkRetirementAndFreshIdentity(t *testing.T) {
	f := newFixture(t)
	runtime, _ := f.connect()
	called := false
	s, err := New(context.Background(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		called = true
		return runtime, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runtime.Close()
	if err = s.recover(context.Background(), runtime); err == nil || called {
		t.Fatalf("caller close authorized recovery: %v called=%v", err, called)
	}
	var missingContext context.Context // Continuation requires an explicit receive-intent lifetime.
	if _, err = New(missingContext, runtime, s.replace); !errors.Is(err, ErrReplacement) {
		t.Fatal(err)
	}
	if _, err = New(t.Context(), runtime, nil); !errors.Is(err, ErrReplacement) {
		t.Fatal("missing replacement accepted", err)
	}
	sessionID := s.ProtocolSessionID()
	s.Close()
	next, err := s.WaitSessionChange(context.Background(), sessionID)
	if err == nil || !next.IsZero() {
		t.Fatalf("closed continuation returned next=%x err=%v", next, err)
	}
}

func sourceBoundarySenderConfig(paths []string, config liveshare.SenderConfig) liveshare.SenderConfig {
	selected := append([]string(nil), paths...)
	config.Source = liveshare.FileSourceFactoryFunc(func(ctx context.Context, source liveshare.FileSourceContext) (liveshare.FileSource, error) {
		return osfs.NewSelectedFileSource(ctx, osfs.SelectedCatalogSourceConfig{Paths: selected, SyntheticRoot: source.SyntheticRoot, Identities: osfs.CatalogIdentitySourceFunc(source.NewIdentity)})
	})
	var err error
	config.CatalogBudget, err = catalog.NewBudgetAccount("test-process", catalog.DefaultProcessBudgetLimits())
	if err != nil {
		panic(err)
	}
	config.CacheBudget, err = contentflow.NewProcessCacheBudget(uint64(64) << 20)
	if err != nil {
		panic(err)
	}
	return config
}

func (transaction *transientFileTransaction) Accept(ctx context.Context) (transfer.FileProgress, error) {
	checkpoint, err := transaction.Checkpoint(ctx)
	if err != nil {
		return transfer.FileProgress{}, err
	}
	progress, err := transfer.ProgressFromCheckpoint(checkpoint)
	return progress, err
}
