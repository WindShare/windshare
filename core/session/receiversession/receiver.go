package receiversession

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/senderauth"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/internal/admissiongate"
	"github.com/windshare/windshare/core/session/internal/sessioncore"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/requestlane"
	"github.com/windshare/windshare/core/session/revisionaccess"
	"github.com/windshare/windshare/core/transfer"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"io"
	"sync"
	"time"
)

type RecordDecoder interface {
	DecodeRevision(catalog.FileID, uint32, []byte) (content.FileRevisionDescriptor, error)
	// DecodeBlockOwned takes over the completed assembly buffer.
	DecodeBlockOwned(content.FileRevisionDescriptor, uint64, []byte) (records.BlockRecord, error)
}

type InstanceSource interface {
	NewReceiverInstanceID() (protocolsession.ReceiverInstanceID, error)
}

type InstanceSourceFunc func() (protocolsession.ReceiverInstanceID, error)

func (function InstanceSourceFunc) NewReceiverInstanceID() (protocolsession.ReceiverInstanceID, error) {
	if function == nil {
		return protocolsession.ReceiverInstanceID{}, session.ErrRuntimeConfig
	}
	return function()
}

type RuntimeResourceLease interface {
	Release()
}

type RuntimeResourceSource interface {
	AcquireReceiverRuntimeResources() (RuntimeResourceLease, error)
}

type PeerSemantics interface {
	protocolsession.SenderControlSemanticValidator
	protocolsession.OperationContinuationClassifier
}

// RootPreloadPolicy controls whether a receiver handshake requests the sender's
// single-page synthetic-root catalog preload in ClientHello. The zero value
// requests preload so initial joins get the zero-RPC root fast path by default;
// reconnect replacements explicitly select RootPreloadOmit because they already
// hold root catalog state and want minimal reconnect handshakes.
type RootPreloadPolicy uint8

const (
	RootPreloadRequest RootPreloadPolicy = iota
	RootPreloadOmit
)

func (policy RootPreloadPolicy) Valid() bool {
	return policy == RootPreloadRequest || policy == RootPreloadOmit
}

func (policy RootPreloadPolicy) RequestsPreload() bool {
	return policy == RootPreloadRequest
}

type FactoryConfig struct {
	ContentRoutePolicy                transferlanes.ContentRoutePolicy
	Descriptor                        catalog.ShareDescriptor
	SessionAuthKey                    []byte
	Sender                            *senderauth.Verifier
	RootPreloadPolicy                 RootPreloadPolicy
	CatalogVerifier                   catalogflow.ObjectVerifier
	RecordDecoder                     RecordDecoder
	ReassemblyProcess                 *contentflow.ReassemblyAccount
	ReassemblyShare                   *contentflow.ReassemblyAccount
	PlaintextProcess                  *transfer.PlaintextBudget
	Random                            io.Reader
	ReceiverInstances                 InstanceSource
	Diagnostics                       diagnostics.Sink
	CatalogProgress                   CatalogScanProgressObserver
	PeerControls                      PeerSemantics
	RuntimeResources                  RuntimeResourceSource
	OperationLimits                   protocolsession.OperationLimits
	RouterLimits                      protocolsession.RouterLimits
	Now                               func() time.Time
	After                             func(time.Duration) <-chan time.Time
	ProtocolObservations              observationstream.Producer[sessionobs.ProtocolObservation]
	LaneSettlementObservationCapacity transferlanes.SettlementObservationCapacity
}

type Factory struct {
	requests                          func(*sessioncore.Runtime) requestClient
	contentRoutePolicy                transferlanes.ContentRoutePolicy
	descriptor                        catalog.ShareDescriptor
	authKey                           []byte
	sender                            *senderauth.Verifier
	rootPreloadPolicy                 RootPreloadPolicy
	verifier                          catalogflow.ObjectVerifier
	decoder                           RecordDecoder
	processReassembly                 *contentflow.ReassemblyAccount
	shareReassembly                   *contentflow.ReassemblyAccount
	plaintextProcess                  *transfer.PlaintextBudget
	random                            *sessioncore.LockedReader
	instances                         InstanceSource
	diagnostics                       diagnostics.Sink
	catalogProgress                   CatalogScanProgressObserver
	semantic                          protocolsession.SenderControlSemanticValidator
	peerSemantics                     PeerSemantics
	resources                         RuntimeResourceSource
	operationLimits                   protocolsession.OperationLimits
	routerLimits                      protocolsession.RouterLimits
	now                               func() time.Time
	after                             func(time.Duration) <-chan time.Time
	protocolObservations              observationstream.Producer[sessionobs.ProtocolObservation]
	laneSettlementObservationCapacity transferlanes.SettlementObservationCapacity

	mu         sync.Mutex
	admissions admissiongate.Gate
	closeDone  chan struct{}
}

func NewFactory(config FactoryConfig) (*Factory, error) {
	if !config.RootPreloadPolicy.Valid() ||
		config.Descriptor.ShareInstance().IsZero() ||
		len(config.SessionAuthKey) != protocolsession.SessionAuthKeyBytes ||
		!config.Sender.Valid() ||
		!ed25519.PublicKey(config.Descriptor.SenderPublicKey()).Equal(config.Sender.PublicKey()) ||
		config.CatalogVerifier == nil || config.RecordDecoder == nil ||
		config.ReassemblyProcess == nil || config.ReassemblyShare == nil || config.PlaintextProcess == nil {
		return nil, session.ErrRuntimeConfig
	}
	if config.Random == nil {
		config.Random = rand.Reader
	}
	lockedRandom := sessioncore.NewLockedReader(config.Random)
	if config.ReceiverInstances == nil {
		config.ReceiverInstances = InstanceSourceFunc(func() (protocolsession.ReceiverInstanceID, error) {
			value := make([]byte, protocolsession.IdentityBytes)
			if _, err := io.ReadFull(lockedRandom, value); err != nil {
				return protocolsession.ReceiverInstanceID{}, err
			}
			return protocolsession.ReceiverInstanceIDFromBytes(value)
		})
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.After == nil {
		config.After = time.After
	}
	semantic, err := newReceiverSenderControlValidator(config.PeerControls)
	if err != nil {
		return nil, errors.Join(session.ErrRuntimeConfig, err)
	}
	return &Factory{
		requests: func(runtime *sessioncore.Runtime) requestClient {
			return sessioncore.NewRequests(runtime)
		},
		descriptor: config.Descriptor, authKey: append([]byte(nil), config.SessionAuthKey...),
		sender:            config.Sender,
		rootPreloadPolicy: config.RootPreloadPolicy,
		verifier:          config.CatalogVerifier, decoder: config.RecordDecoder,
		processReassembly: config.ReassemblyProcess, shareReassembly: config.ReassemblyShare,
		plaintextProcess: config.PlaintextProcess, random: lockedRandom,
		instances:          config.ReceiverInstances,
		contentRoutePolicy: config.ContentRoutePolicy,
		catalogProgress:    config.CatalogProgress, semantic: semantic, peerSemantics: config.PeerControls,
		resources:       config.RuntimeResources,
		operationLimits: config.OperationLimits, routerLimits: config.RouterLimits,
		now: config.Now, after: config.After,
		diagnostics:                       config.Diagnostics,
		protocolObservations:              config.ProtocolObservations,
		laneSettlementObservationCapacity: config.LaneSettlementObservationCapacity,
		closeDone:                         make(chan struct{}),
	}, nil
}

func (factory *Factory) Connect(ctx context.Context, channel protocolsession.FrameChannel, route transferlanes.Route) (result *Runtime, resultErr error) {
	if factory == nil || channel == nil || ctx == nil {
		return nil, session.ErrRuntimeConfig
	}
	admissionContext, endAdmission, ok := factory.beginAdmission(ctx)
	if !ok {
		return nil, session.ErrRuntimeClosed
	}
	defer endAdmission()
	ctx = admissionContext
	resourceLease, err := factory.acquireRuntimeResources()
	if err != nil {
		return nil, err
	}
	leaseTransferred := false
	defer func() {
		if !leaseTransferred && resourceLease != nil {
			resourceLease.Release()
		}
	}()
	handshake, err := factory.completeReceiverHandshake(ctx, channel)
	if err != nil {
		return nil, err
	}
	keys := handshake.keys
	handOff := sessioncore.HandOff(channel, handshake.receive)
	wire, err := sessioncore.New(sessioncore.Config{
		Share: factory.descriptor.ShareInstance(), Role: protocolsession.RoleReceiver, Keys: keys,
		LaneID: handshake.lane.ID, LaneEpoch: handshake.lane.Epoch, Channel: handOff,
		Random: factory.random, Validator: protocolsession.SenderMessageValidator(factory.semantic),
		Continuations:   factory.peerSemantics,
		OperationLimits: factory.operationLimits, RouterLimits: factory.routerLimits, Now: factory.now,
		ProtocolObservations: factory.protocolObservations,
		// Keep the measured handshake duration even when ServerHello carries a
		// bounded root preload: it remains real upper-bound latency evidence for
		// this relay path, whereas falling back to requestlane.InitialResponse
		// would penalize fast initial relays and underestimate slower ones.
		InitialRequestTiming: requestlane.New(handshake.responseTime),
	})
	if err != nil {
		keys.Destroy()
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			wire.AbortBeforeStart()
		}
	}()
	rpc := factory.requests(wire)
	if err := wire.AddFinalizer(rpc.Close); err != nil {
		return nil, err
	}
	if err := rpc.Register(); err != nil {
		return nil, err
	}
	catalogClient, err := catalogflow.NewClient(catalogflow.ClientConfig{
		ShareInstance: factory.descriptor.ShareInstance(),
		Diagnostics:   factory.diagnostics,
		Transport:     rpcCatalogTransport{rpc: rpc, progress: factory.catalogProgress},
		Verifier:      factory.verifier,
	})
	if err != nil {
		return nil, err
	}
	sessionReassembly, err := contentflow.NewReassemblyAccount(
		fmt.Sprintf("receiver-%x", keys.ProtocolSessionID()),
		contentflow.ReassemblyLimits{
			Bytes:   contentflow.DefaultSessionReassemblyBytes,
			Records: contentflow.DefaultSessionReassemblyRecords,
		},
	)
	if err != nil {
		return nil, err
	}
	assembler, err := contentflow.NewAssembler(keys.ProtocolSessionID(), contentflow.ReassemblyHierarchy{
		Process: factory.processReassembly, Share: factory.shareReassembly, Session: sessionReassembly,
	}, factory.now)
	if err != nil {
		return nil, err
	}
	assemblerTransferred := false
	defer func() {
		if !assemblerTransferred {
			assembler.Close()
		}
	}()
	revisions := newReceiverRevisionClient(rpc, factory.decoder, factory.descriptor.ChunkSize(), factory.after)
	initialLane := handshake.lane
	blockLane := &receiverBlockLane{
		identity: initialLane, rpc: rpc, assembler: assembler, decoder: factory.decoder, revisions: revisions,
	}
	lanes, err := transferlanes.New(transferlanes.Config{
		Diagnostics:       factory.diagnostics,
		ProtocolSessionID: keys.ProtocolSessionID(), Now: factory.now, After: factory.after,
		SettlementObservationCapacity: factory.laneSettlementObservationCapacity,
		ContentRoutePolicy:            factory.contentRoutePolicy,
	})
	if err != nil {
		return nil, err
	}
	lanesTransferred := false
	defer func() {
		if !lanesTransferred {
			lanes.Close()
		}
	}()
	if err := lanes.Add(
		transferlanes.Identity{ID: initialLane.ID, Epoch: initialLane.Epoch},
		route,
		blockLane,
	); err != nil {
		return nil, err
	}
	broker, err := transfer.NewBlockBroker(transfer.BlockBrokerConfig{
		ShareInstance: factory.descriptor.ShareInstance(), Blocks: lanes, ProcessBudget: factory.plaintextProcess,
	})
	if err != nil {
		return nil, err
	}
	brokerTransferred := false
	defer func() {
		if !brokerTransferred {
			resultErr = errors.Join(resultErr, broker.Close())
		}
	}()
	receiver := &Runtime{
		core: wire, lifecycle: wire, descriptor: factory.descriptor, preloadedRoot: handshake.preloadedRoot, rpc: rpc,
		catalog: catalogClient, revisions: revisions, assembler: assembler, laneSet: lanes, broker: broker,
		sender: factory.sender, decoder: factory.decoder,
		semantic: factory.semantic, resourceLease: resourceLease,
	}
	if err := receiver.bindRevisionAccess(); err != nil {
		return nil, err
	}
	assemblerTransferred = true
	lanesTransferred = true
	brokerTransferred = true
	leaseTransferred = true
	// Emit handshake preload settlement only after all fallible Connect assembly
	// succeeds, while still preceding runtime startup events.
	factory.observeHandshakeRootPreloadSuccess(keys.ProtocolSessionID(), handshake, handshake.preloadedRoot != nil)
	receiver.startReceiver()
	started = true
	return receiver, nil
}

type receiverHandshake struct {
	responseTime               time.Duration
	keys                       protocolsession.SessionKeys
	lane                       session.LaneIdentity
	receive                    <-chan framechannel.Frame
	preloadedRoot              *catalog.CatalogPage
	requestedRootPreload       bool
	rootPreloadCiphertextBytes uint32
}

func (factory *Factory) completeReceiverHandshake(
	ctx context.Context,
	channel protocolsession.FrameChannel,
) (receiverHandshake, error) {
	receive := channel.Recv()
	receiverPrivate, err := ecdh.X25519().GenerateKey(factory.random)
	if err != nil {
		return receiverHandshake{}, errors.Join(session.ErrHandshake, err)
	}
	receiverNonce := make([]byte, protocolsession.HandshakeNonceBytes)
	if _, err := io.ReadFull(factory.random, receiverNonce); err != nil {
		return receiverHandshake{}, errors.Join(session.ErrHandshake, err)
	}
	receiverID, err := factory.instances.NewReceiverInstanceID()
	if err != nil || receiverID.IsZero() {
		return receiverHandshake{}, errors.Join(session.ErrHandshake, err)
	}
	flags := protocolsession.ClientHelloFlagsNone
	if factory.rootPreloadPolicy.RequestsPreload() {
		flags = protocolsession.ClientHelloFlagRequestRootPreload
	}
	client, err := protocolsession.NewClientHello(
		factory.descriptor.ShareInstance(), receiverID, receiverNonce, receiverPrivate.PublicKey(), factory.authKey, flags,
	)
	if err != nil {
		return receiverHandshake{}, errors.Join(session.ErrHandshake, err)
	}
	started := factory.now()
	if err := channel.Send(ctx, framechannel.Frame(client.Encoded())); err != nil {
		return receiverHandshake{}, errors.Join(session.ErrHandshake, err)
	}
	serverBytes, err := sessioncore.ReceiveHandshake(ctx, receive)
	if err != nil {
		return receiverHandshake{}, err
	}
	responseTime := factory.now().Sub(started)
	server, err := protocolsession.ParseServerHello(serverBytes, client, factory.sender)
	if err != nil {
		factory.observeHandshakeRootPreloadParseFailure(responseTime, err)
		return receiverHandshake{}, sessionProtocolBoundaryError(errors.Join(session.ErrHandshake, err))
	}
	lane := session.LaneIdentity{ID: server.InitialLaneID(), Epoch: server.InitialLaneEpoch()}
	ciphertextBytes := server.RootPreloadCiphertextLen()
	keys, rootCatalogPreload, err := protocolsession.DeriveReceiverSession(receiverPrivate, factory.authKey, client, server)
	if err != nil {
		if errors.Is(err, protocolsession.ErrServerHelloPreloadAuth) {
			factory.observeHandshakeRootPreloadFailure(
				server.ProtocolSessionID(), lane,
				sessionobs.HandshakeRootPreloadFailureAuth, ciphertextBytes, responseTime,
			)
		}
		return receiverHandshake{}, sessionProtocolBoundaryError(errors.Join(session.ErrHandshake, err))
	}
	preloadedRoot, err := factory.admitPreloadedRoot(ctx, rootCatalogPreload)
	// Enforce the caller/factory cancellation boundary regardless of preload
	// presence: local cancellation (including multi-relay race loss) destroys
	// derived keys and ends an unsettled handshake without assembling a Runtime
	// or fabricating a preload trace.
	if ctxErr := ctx.Err(); ctxErr != nil {
		keys.Destroy()
		return receiverHandshake{}, ctxErr
	}
	if err != nil {
		factory.observeHandshakeRootPreloadFailure(
			keys.ProtocolSessionID(), lane,
			sessionobs.HandshakeRootPreloadFailureCatalog, ciphertextBytes, responseTime,
		)
		keys.Destroy()
		return receiverHandshake{}, sessionProtocolBoundaryError(errors.Join(session.ErrHandshake, err))
	}
	return receiverHandshake{
		keys: keys, lane: lane, receive: receive, responseTime: responseTime,
		preloadedRoot: preloadedRoot, requestedRootPreload: factory.rootPreloadPolicy.RequestsPreload(),
		rootPreloadCiphertextBytes: ciphertextBytes,
	}, nil
}

// admitPreloadedRoot verifies an optional synthetic-root page 0 delivered in
// ServerHello against the exact same canonical catalog invariants enforced on
// live LIST_CHILDREN responses, failing closed before session startup on any
// mismatch or structural violation.
func (factory *Factory) admitPreloadedRoot(
	ctx context.Context,
	preload protocolsession.PreloadedRootCatalog,
) (*catalog.CatalogPage, error) {
	if !preload.Present() {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload := preload.Bytes()
	rootID := factory.descriptor.SyntheticRoot()
	request, err := catalogflow.NewListRequest(rootID, nil, 0)
	if err != nil {
		return nil, err
	}
	verified, err := factory.verifier.Verify(ctx, factory.descriptor.ShareInstance(), request, payload)
	if err != nil {
		return nil, err
	}
	if verified.Failure != nil || verified.Page.ShareInstance().IsZero() {
		return nil, catalogflow.ErrUnverifiedObject
	}
	page := verified.Page
	if page.ShareInstance() != factory.descriptor.ShareInstance() ||
		page.DirectoryID() != rootID ||
		page.PageIndex() != 0 ||
		page.PageCount() != 1 ||
		!page.Terminal() ||
		!page.Previous().IsZero() {
		return nil, catalogflow.ErrObjectIdentity
	}
	for _, entry := range page.Entries() {
		if entry.NodeID() == rootID.NodeID() {
			return nil, catalogflow.ErrObjectIdentity
		}
	}
	// Run the same generation-level invariants enforced on streamed directories
	// (commitment presence, canonical order, sibling collision, duplicate node IDs)
	// without materializing an unused DirectorySnapshot in catalogflow.Client.
	var validator catalog.DirectoryGenerationValidator
	if err := validator.AcceptPage(page); err != nil {
		return nil, err
	}
	if _, err := validator.Finish(); err != nil {
		return nil, err
	}
	return &page, nil
}

func (factory *Factory) acquireRuntimeResources() (RuntimeResourceLease, error) {
	if factory.resources == nil {
		return nil, nil
	}
	lease, err := factory.resources.AcquireReceiverRuntimeResources()
	if err != nil {
		return nil, err
	}
	if lease == nil {
		return nil, session.ErrRuntimeConfig
	}
	return lease, nil
}

type Runtime struct {
	lifecycle       lifecycle
	core            *sessioncore.Runtime
	descriptor      catalog.ShareDescriptor
	preloadedRoot   *catalog.CatalogPage
	sender          *senderauth.Verifier
	decoder         RecordDecoder
	rpc             requestClient
	catalog         *catalogflow.Client
	revisions       *receiverRevisionClient
	access          *revisionaccess.Reader
	assembler       *contentflow.Assembler
	laneSet         *transferlanes.Set
	broker          *transfer.BlockBroker
	semantic        protocolsession.SenderControlSemanticValidator
	resourceLease   RuntimeResourceLease
	prefetchMu      sync.Mutex
	prefetchClosed  bool
	prefetchedDirs  map[catalog.DirectoryID][]catalog.CatalogPage
	prefetchedBytes uint64
	cleanupOnce     sync.Once
	cleanupMu       sync.Mutex
	cleanupErr      error
}

func (runtime *Runtime) startReceiver() {
	// Both registries retain the runtime-lane then content-lane lock order.
	runtime.core.ConfigureLanes(func(identity session.LaneIdentity) time.Duration {
		return runtime.laneSet.EstimateQueuedContent(transferlanes.Identity{ID: identity.ID, Epoch: identity.Epoch})
	}, func(identity session.LaneIdentity) {
		runtime.laneSet.Remove(transferlanes.Identity{ID: identity.ID, Epoch: identity.Epoch})
	})
	runtime.core.Start()
}

func (runtime *Runtime) Descriptor() catalog.ShareDescriptor { return runtime.descriptor }

// PreloadedRootPage returns the authenticated single-page synthetic root
// delivered in ServerHello when available.
func (runtime *Runtime) PreloadedRootPage() (catalog.CatalogPage, bool) {
	if runtime == nil {
		return catalog.CatalogPage{}, false
	}
	runtime.prefetchMu.Lock()
	page := runtime.preloadedRoot
	runtime.prefetchMu.Unlock()
	if page == nil {
		return catalog.CatalogPage{}, false
	}
	return *page, true
}

func (runtime *Runtime) preloadedRootFor(directory catalog.DirectoryID) (catalog.CatalogPage, bool) {
	if runtime == nil || directory != runtime.descriptor.SyntheticRoot() {
		return catalog.CatalogPage{}, false
	}
	return runtime.PreloadedRootPage()
}

// Catalog exposes the underlying wire-level catalogflow.Client directly.
// Operations on it bypass session-level caches (preloadedRoot and one-shot
// prefetch) and issue live LIST_CHILDREN RPCs; production directory reads
// should use TransferDependencies.OpenDirectoryPagesWithPolicy or
// PreloadedRootPage instead.
func (runtime *Runtime) Catalog() *catalogflow.Client { return runtime.catalog }

func (runtime *Runtime) LaneSet() *transferlanes.Set { return runtime.laneSet }

func (runtime *Runtime) BlockBroker() *transfer.BlockBroker { return runtime.broker }

func (runtime *Runtime) OpenRevision(
	ctx context.Context,
	file catalog.FileID,
) (revisionaccess.Lease, error) {
	return (receiverLeaseDependencies{runtime: runtime}).OpenLease(ctx, file, revisionaccess.OpenInteractive)
}

func (runtime *Runtime) ReleaseRevision(ctx context.Context, lease content.LeaseID) error {
	return (receiverLeaseDependencies{runtime: runtime}).ReleaseLease(ctx, lease)
}

// RejectShareIdentity ends authority after the application authenticates a
// contradictory share descriptor. It cannot authorize path recovery, and keeps
// the protocol cause distinct from the component cancellation used for cleanup.
func (runtime *Runtime) RejectShareIdentity(cause error) {
	if runtime == nil || runtime.core == nil || cause == nil {
		return
	}
	runtime.core.Fail(sessionProtocolBoundaryError(cause))
	runtime.BeginClose()
}

func (runtime *Runtime) Close() {
	if runtime == nil {
		return
	}
	runtime.BeginClose()
	runtime.WaitClosed()
}

// CleanupError is final after Done closes. It preserves resource-settlement
// failures independently of the protocol cause that originally stopped a session.
func (runtime *Runtime) CleanupError() error {
	if runtime == nil {
		return nil
	}
	runtime.cleanupMu.Lock()
	defer runtime.cleanupMu.Unlock()
	return runtime.cleanupErr
}

func (runtime *Runtime) BeginClose() {
	if runtime == nil {
		return
	}
	// Claim termination and cancel session lifetime before stopping owned
	// components so callers woken by a component Stop never observe a live
	// Lifetime() and misclassify teardown as caller cancellation or a local
	// dependency fault. Publish only after every component is frozen.
	var claim sessioncore.TerminationClaim
	if runtime.core != nil {
		claim = runtime.core.ClaimTermination(sessioncore.TerminationForcedClose)
		runtime.core.CancelLifetime()
	}
	// Receiver callbacks may request shutdown themselves. Component Stop methods
	// freeze/cancel without joining; the runtime owner performs ordered joins in
	// finalization so cached plaintext and new lane attempts disappear immediately.
	runtime.clearPrefetchedDirectories()
	if runtime.access != nil {
		runtime.access.Stop()
	}
	runtime.catalog.Stop()
	runtime.revisions.stop()
	runtime.broker.Stop()
	runtime.laneSet.Stop()
	claim.Publish()
}

func (runtime *Runtime) WaitClosed() {
	if runtime != nil {
		runtime.core.WaitClosed()
	}
}

func (runtime *Runtime) releaseOwnedResources() {
	runtime.cleanupOnce.Do(func() {
		runtime.clearPrefetchedDirectories()
		// Catalog loads can be inside user progress or verifier callbacks after the
		// RPC sink closes. Join them before releasing the verifier/key-tree lease.
		if runtime.access != nil {
			runtime.access.Stop()
		}
		runtime.catalog.Close()
		runtime.revisions.close()
		// A winning fetch may leave canceled hedges owned by LaneSet. Join those
		// workers before interpreting the broker's remaining capacity as a leak.
		runtime.broker.Stop()
		runtime.laneSet.Close()
		brokerErr := runtime.broker.Close()
		runtime.cleanupMu.Lock()
		if brokerErr != nil {
			runtime.cleanupErr = fmt.Errorf("receiver session %v plaintext settlement: %w", runtime.ProtocolSessionID(), brokerErr)
		}
		runtime.cleanupMu.Unlock()
		runtime.assembler.Close()
		// Every callback that can use these aliases has joined. Shed them before the
		// resource lease is released so this closed runtime cannot pin shared crypto.
		runtime.decoder = nil
		runtime.semantic = nil
		runtime.sender = nil
		if runtime.resourceLease != nil {
			runtime.resourceLease.Release()
			runtime.resourceLease = nil
		}
	})
}

// BindDownloadMetrics binds one generation's availability and delivery producers
// to the same download observation without sharing their synchronization state.
func (runtime *Runtime) BindDownloadMetrics(metrics *downloadmetrics.Metrics) {
	runtime.laneSet.BindDownloadMetrics(metrics)
	runtime.broker.BindDownloadMetrics(metrics)
}
