package liveshare

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	framechannel "github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/internal/testoutputroot"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/session/protocolsession"

	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs"
)

func TestPreparedSenderAndReceiverOwnSuite02Bootstrap(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file.bin"), []byte("live content"), 0o600); err != nil {
		t.Fatal(err)
	}
	sender, err := PrepareSender(context.Background(), SenderConfig{CatalogBudget: testCatalogBudget(), CacheBudget: testCacheBudget(),
		RevisionCapacity: newTestRevisionCapacity(t),
		Source:           testFileSource([]string{root}), Relays: []string{"ws://127.0.0.1:8484"}, ChunkSize: catalog.MinChunkSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sender.Close() })
	if err := sender.AuthorizeRegistration(); err != nil {
		t.Fatal(err)
	}
	capability := sender.Capability()
	if capability.Suite != link.SuiteSenderAuthenticated || len(capability.PKHash) != link.PKHashBytes {
		t.Fatalf("capability = %+v", capability)
	}
	material := sender.Registration()
	if len(material.Descriptor) == 0 || len(material.SenderPrivateKey) == 0 || len(material.ShareInstance) != catalog.IdentityBytes {
		t.Fatalf("registration material = %+v", material)
	}
	receiver, err := PrepareReceiver(ReceiverConfig{Capacity: testReceiveCapacity(t), Capability: capability, DescriptorObject: material.Descriptor})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(receiver.Close)
	if !bytes.Equal(receiver.Descriptor().ShareInstance().Bytes(), material.ShareInstance) ||
		receiver.Descriptor().SyntheticRoot().IsZero() {
		t.Fatal("receiver descriptor changed authenticated bootstrap identity")
	}
	copyOfCapability := sender.Capability()
	copyOfCapability.ReadSecret[0] ^= 0xff
	if sender.Capability().ReadSecret[0] == copyOfCapability.ReadSecret[0] {
		t.Fatal("sender leaked mutable capability secret storage")
	}
	readSecretAlias, sessionAuthAlias, privateKeyAlias := sender.capability.ReadSecret, sender.sessionAuthKey, sender.privateKey
	if len(readSecretAlias) == 0 || len(sessionAuthAlias) == 0 || len(privateKeyAlias) == 0 ||
		bytes.Equal(readSecretAlias, make([]byte, len(readSecretAlias))) ||
		bytes.Equal(sessionAuthAlias, make([]byte, len(sessionAuthAlias))) ||
		bytes.Equal(privateKeyAlias, make([]byte, len(privateKeyAlias))) {
		t.Fatal("prepared sender did not populate observable parent secret aliases")
	}
	if err := sender.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readSecretAlias, make([]byte, len(readSecretAlias))) ||
		!bytes.Equal(sessionAuthAlias, make([]byte, len(sessionAuthAlias))) ||
		!bytes.Equal(privateKeyAlias, make([]byte, len(privateKeyAlias))) {
		t.Fatal("closed sender left secret bytes in retained parent aliases")
	}
	sender.mu.Lock()
	retainedOwnedGraph := sender.runtimeFactory != nil || sender.cache != nil || sender.catalogAccess != nil || sender.revisionStore != nil ||
		sender.catalogStore != nil || sender.source != nil || sender.keyTree != nil || sender.random != nil
	sender.mu.Unlock()
	if retainedOwnedGraph {
		t.Fatal("closed sender retained its destroyed resource graph")
	}
	if len(sender.Capability().ReadSecret) != 0 || len(sender.Registration().SenderPrivateKey) != 0 {
		t.Fatal("closed sender retained exposed secret material")
	}
	if err := sender.AuthorizeRegistration(); err == nil {
		t.Fatal("closed sender authorized relay registration")
	}
	if _, err := sender.NewRuntimeFactory(testRuntimeFactoryConfig(&testTerminalConnectivity{})); err == nil {
		t.Fatal("closed sender built a runtime factory")
	}
	if err := sender.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareReceiverRejectsSuite01(t *testing.T) {
	if _, err := PrepareReceiver(ReceiverConfig{Capacity: testReceiveCapacity(t), Capability: link.Link{Suite: 0x01}}); err == nil {
		t.Fatal("suite-01 capability entered the production receiver")
	}
}

// Nothing public commits to the read secret, so a mistyped separate key passes
// link parsing and first fails when the descriptor does not authenticate.
func TestPrepareReceiverReportsDescriptorAuthenticationFailure(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file.bin"), []byte("live content"), 0o600); err != nil {
		t.Fatal(err)
	}
	sender, err := PrepareSender(context.Background(), SenderConfig{CatalogBudget: testCatalogBudget(), CacheBudget: testCacheBudget(),
		RevisionCapacity: newTestRevisionCapacity(t),
		Source:           testFileSource([]string{root}), Relays: []string{"ws://127.0.0.1:8484"}, ChunkSize: catalog.MinChunkSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	descriptor := sender.Registration().Descriptor
	mistyped := sender.Capability()
	mistyped.ReadSecret[0] ^= 0xff
	if _, err := PrepareReceiver(ReceiverConfig{Capacity: testReceiveCapacity(t), Capability: mistyped, DescriptorObject: descriptor}); !errors.Is(err, ErrDescriptorAuthentication) {
		t.Fatalf("mistyped read secret error = %v, want ErrDescriptorAuthentication", err)
	}
	// A structurally invalid relay object is not a ciphertext authentication failure.
	if _, err := PrepareReceiver(ReceiverConfig{Capacity: testReceiveCapacity(t), Capability: sender.Capability(), DescriptorObject: []byte{1}}); err == nil || errors.Is(err, ErrDescriptorAuthentication) {
		t.Fatalf("malformed descriptor error = %v, want a non-auth failure", err)
	}
}

func TestLiveShareFacadeTransfersProgressiveDirectoryToDurableOutput(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("facade-transfer"), 300)
	if err := os.WriteFile(filepath.Join(root, "nested", "file.bin"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sender, err := PrepareSender(context.Background(), SenderConfig{CatalogBudget: testCatalogBudget(), CacheBudget: testCacheBudget(),
		RevisionCapacity: newTestRevisionCapacity(t),
		Source:           testFileSource([]string{root}), Relays: []string{"ws://127.0.0.1:8484"}, ChunkSize: catalog.MinChunkSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	receiver, err := PrepareReceiver(ReceiverConfig{Capacity: testReceiveCapacity(t),
		Capability: sender.Capability(), DescriptorObject: sender.Registration().Descriptor,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	terminal := &testTerminalConnectivity{}
	config := testRuntimeFactoryConfig(terminal)
	factory, err := sender.NewRuntimeFactory(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sender.NewRuntimeFactory(config); err == nil {
		t.Fatal("sender built a second runtime factory over the same authority")
	}
	senderChannel, receiverChannel := newFacadeChannelPair()
	accepted := make(chan struct {
		runtime *sendersession.Runtime
		err     error
	}, 1)
	go func() {
		runtime, err := factory.Accept(context.Background(), senderChannel)
		accepted <- struct {
			runtime *sendersession.Runtime
			err     error
		}{runtime: runtime, err: err}
	}()
	receiverRuntime, err := receiver.Connect(context.Background(), receiverChannel, transferlanes.RouteRelay)
	if err != nil {
		t.Fatal(err)
	}
	defer receiverRuntime.Close()
	acceptedResult := <-accepted
	if acceptedResult.err != nil {
		t.Fatal(acceptedResult.err)
	}
	defer acceptedResult.runtime.Close()
	capacitySessions := sender.revisionStore.CapacitySnapshot().Sessions()
	if len(capacitySessions) != 1 || capacitySessions[0].Limits() != content.DefaultSessionCapacityLimits() {
		t.Fatalf("authenticated sender session capacity = %+v", capacitySessions)
	}
	outputFixture := testoutputroot.New(t)
	outputRoot := outputFixture.RootPath
	output, err := osfs.NewOutputAuthority(osfs.OutputConfig{
		RootPath: outputRoot, CreateRoot: outputFixture.CreateRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := output.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, statErr := os.Stat(outputRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("output authority created its root before terminal selection: %v", statErr)
	}
	// Closing the facade ends admission, but the connected runtime must retain
	// its authenticated session until its own lifecycle ends.
	receiver.Close()
	rules, _ := transfer.NewSelectionRules(true, nil)
	selection, err := transfer.NewSelectionSpec(
		receiverRuntime.Descriptor().ShareInstance(), receiverRuntime.Descriptor().SyntheticRoot(),
		rules,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := output.PrepareDestination(context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup, err := output.SelectOperation(context.Background(), selection, receivecontract.AutomaticOperation())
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
	job, err := receiverRuntime.NewTransferJob(intent, jobID, operation, diagnostics.Sink{})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(context.Background())
	if result.Outcome != transfer.DirectTreeOutcomeSuccess ||
		result.Settlement.Kind() != transfer.DirectTreeSettlementSuccess ||
		result.SucceededFiles != 1 || result.TerminationCause != nil ||
		result.TransferJobID != jobID || result.ReceiveIntentDigest != intent.Digest() || result.ReceiveIntent.IsZero() {
		t.Fatalf("job result = %+v", result)
	}
	destination, _ := intent.MaterializationPlan().DestinationReservation()
	written, err := os.ReadFile(filepath.Join(outputRoot, destination.PhysicalName(), "tree", "nested", "file.bin"))
	if err != nil || !bytes.Equal(written, payload) {
		t.Fatalf("output bytes = %d, %v", len(written), err)
	}
	if active := factory.ActiveSessions(); active != 1 {
		t.Fatalf("active sender sessions before facade close = %d", active)
	}
	if err := sender.Close(); err != nil {
		t.Fatal(err)
	}
	if active := factory.ActiveSessions(); active != 0 {
		t.Fatalf("active sender sessions after facade close = %d", active)
	}
	stops, cleanups := terminal.snapshot()
	if stops != 1 || cleanups != 1 {
		t.Fatalf("terminal calls = stop %d cleanup %d", stops, cleanups)
	}
}

type testTerminalConnectivity struct {
	mu       sync.Mutex
	stops    int
	cleanups int
}

type testSenderPeerHandler struct{}

func (testSenderPeerHandler) HandleMessage(context.Context, protocolsession.Operation, protocolsession.Message) error {
	return nil
}
func (testSenderPeerHandler) Cancel(context.Context, protocolsession.Operation) error {
	return nil
}
func (testSenderPeerHandler) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}
func (testSenderPeerHandler) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}
func (testSenderPeerHandler) Close() {}

func testRuntimeFactoryConfig(terminal sendersession.TerminalConnectivity) RuntimeFactoryConfig {
	return RuntimeFactoryConfig{
		TerminalConnectivity: terminal,
		PeerHandlers: sendersession.PeerHandlerFactoryFunc(
			func(sendersession.PeerSession) (sendersession.PeerHandler, error) {
				return testSenderPeerHandler{}, nil
			},
		),
	}
}

func (connectivity *testTerminalConnectivity) StopRecovery() {
	connectivity.mu.Lock()
	connectivity.stops++
	connectivity.mu.Unlock()
}

func (connectivity *testTerminalConnectivity) Cleanup(context.Context) error {
	connectivity.mu.Lock()
	connectivity.cleanups++
	connectivity.mu.Unlock()
	return nil
}

func (connectivity *testTerminalConnectivity) snapshot() (int, int) {
	connectivity.mu.Lock()
	defer connectivity.mu.Unlock()
	return connectivity.stops, connectivity.cleanups
}

type facadePipe struct {
	mu     sync.Mutex
	inbox  [2]chan framechannel.Frame
	closed [2]bool
}

type facadeChannel struct {
	pipe  *facadePipe
	index int
}

func newFacadeChannelPair() (*facadeChannel, *facadeChannel) {
	pipe := &facadePipe{inbox: [2]chan framechannel.Frame{
		make(chan framechannel.Frame, 2_048), make(chan framechannel.Frame, 2_048),
	}}
	return &facadeChannel{pipe: pipe}, &facadeChannel{pipe: pipe, index: 1}
}

func (channel *facadeChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	channel.pipe.mu.Lock()
	defer channel.pipe.mu.Unlock()
	target := 1 - channel.index
	if channel.pipe.closed[channel.index] || channel.pipe.closed[target] {
		return io.ErrClosedPipe
	}
	if err := ctx.Err(); err != nil {
		return ctx.Err()
	}
	channel.pipe.inbox[target] <- bytes.Clone(frame)
	return nil
}

func (channel *facadeChannel) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return channel.Send(ctx, frame)
}

func (channel *facadeChannel) Recv() <-chan framechannel.Frame {
	return channel.pipe.inbox[channel.index]
}

func (channel *facadeChannel) State() framechannel.ChannelState {
	channel.pipe.mu.Lock()
	defer channel.pipe.mu.Unlock()
	if channel.pipe.closed[channel.index] {
		return framechannel.Closed
	}
	return framechannel.Open
}

func (channel *facadeChannel) Close() error {
	channel.pipe.mu.Lock()
	if !channel.pipe.closed[channel.index] {
		channel.pipe.closed[channel.index] = true
		close(channel.pipe.inbox[channel.index])
	}
	channel.pipe.mu.Unlock()
	return nil
}

func TestPreparedReceiverRejectsConnectAfterClose(t *testing.T) {
	receiver := &PreparedReceiver{closed: true}
	if _, err := receiver.Connect(context.Background(), nil, transferlanes.RouteRelay); err == nil {
		t.Fatal("closed receiver accepted a channel")
	}
	receiver.Close()
}

func TestPrepareSenderClosesEveryPartiallyBuiltAuthority(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "selected.bin")
	if err := os.WriteFile(filename, []byte("failure matrix"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, available := range []int{0, 32, 48, 64, 80, 96, 112, 124} {
		t.Run(fmt.Sprintf("random-bytes-%d", available), func(t *testing.T) {
			if sender, err := PrepareSender(context.Background(), SenderConfig{CatalogBudget: testCatalogBudget(), CacheBudget: testCacheBudget(),
				RevisionCapacity: newTestRevisionCapacity(t),
				Source:           testFileSource([]string{filename}), Relays: []string{"ws://127.0.0.1:8484"},
				ChunkSize: catalog.MinChunkSize, Random: &budgetReader{remaining: available},
			}); err == nil {
				_ = sender.Close()
				t.Fatal("bounded random source unexpectedly completed preparation")
			}
		})
	}
	if _, err := PrepareSender(context.Background(), SenderConfig{CatalogBudget: testCatalogBudget(), CacheBudget: testCacheBudget()}); err == nil {
		t.Fatal("empty sender config was accepted")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PrepareSender(cancelled, SenderConfig{CatalogBudget: testCatalogBudget(), CacheBudget: testCacheBudget(), Source: testFileSource([]string{filename}), Relays: []string{"ws://relay"}}); err == nil {
		t.Fatal("cancelled preparation was accepted")
	}
	if _, err := PrepareSender(context.Background(), SenderConfig{CatalogBudget: testCatalogBudget(), CacheBudget: testCacheBudget(),
		RevisionCapacity: newTestRevisionCapacity(t),
		Source:           testFileSource([]string{filename}), Relays: []string{"ws://relay"}, ChunkSize: catalog.MinChunkSize + 1,
	}); err == nil {
		t.Fatal("invalid chunk geometry was accepted")
	}
	if _, err := PrepareSender(context.Background(), SenderConfig{CatalogBudget: testCatalogBudget(), CacheBudget: testCacheBudget(),
		RevisionCapacity: newTestRevisionCapacity(t),
		Source:           testFileSource([]string{filename}), Relays: []string{"ws://relay"}, Now: func() time.Time { return time.Unix(-1, 0) },
	}); err == nil {
		t.Fatal("non-portable descriptor creation time was accepted")
	}
	var nilSender *PreparedSender
	if err := nilSender.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareReceiverRejectsMalformedBootstrap(t *testing.T) {
	capability := link.Link{
		Suite: link.SuiteSenderAuthenticated, ReadSecret: bytes.Repeat([]byte{1}, link.ReadSecretBytes),
		PKHash: bytes.Repeat([]byte{2}, link.PKHashBytes), ShareID: "not-base64", Relays: []string{"ws://relay"},
	}
	if _, err := PrepareReceiver(ReceiverConfig{Capacity: testReceiveCapacity(t), Capability: capability, DescriptorObject: []byte{1}}); err == nil {
		t.Fatal("malformed share identity was accepted")
	}
	shareID, _ := link.ShareIDForSenderKeyHash(capability.PKHash)
	capability.ShareID = shareID
	if _, err := PrepareReceiver(ReceiverConfig{Capacity: testReceiveCapacity(t), Capability: capability, DescriptorObject: []byte{1}}); err == nil {
		t.Fatal("malformed descriptor object was accepted")
	}
	var nilReceiver *PreparedReceiver
	nilReceiver.Close()
}

type budgetReader struct{ remaining int }

func (reader *budgetReader) Read(destination []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	count := min(len(destination), reader.remaining)
	for index := range count {
		destination[index] = byte(index + 1)
	}
	reader.remaining -= count
	if count != len(destination) {
		return count, io.ErrUnexpectedEOF
	}
	return count, nil
}
