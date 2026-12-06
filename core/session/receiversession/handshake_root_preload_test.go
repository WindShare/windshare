package receiversession

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
)

func TestHandshakeRootPreloadEliminatesSyntheticRootRPCs(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)

	entry, err := catalog.NewDirectoryEntry(fixture.directoryID, "folder", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	rootPage, rootPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](6),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}

	var rootCatalogRequests atomic.Int32
	rootPreload, err := protocolsession.NewPreloadedRootCatalog(rootPayload.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	rootPreloadState, err := sendersession.RootCatalogPreloadReady(rootPreload)
	if err != nil {
		t.Fatal(err)
	}
	senderConfig := fixture.senderConfig
	senderConfig.RootCatalogPreload = rootPreloadState
	senderConfig.Catalog = sendersession.CatalogFactoryFunc(func() (*catalogflow.AddressedSenderService, error) {
		return catalogflow.NewAddressedSenderService(fixture.share, countingRootPageSource{
			root:    fixture.syntheticRoot,
			payload: rootPayload,
			counter: &rootCatalogRequests,
		})
	})
	senderFactory, err := sendersession.NewFactory(senderConfig)
	if err != nil {
		t.Fatal(err)
	}
	// Zero-value RootPreloadPolicy defaults to RootPreloadRequest.
	receiverConfig := fixture.receiverConfig
	receiverFactory, err := NewFactory(receiverConfig)
	if err != nil {
		t.Fatal(err)
	}

	sender, receiver := connectVerticalPair(t, senderFactory, receiverFactory)
	defer sender.Close()
	defer receiver.Close()

	preloaded, ok := receiver.PreloadedRootPage()
	if !ok || preloaded.Commitment() != rootPage.Commitment() {
		t.Fatalf("PreloadedRootPage = (%v, %v), want commitment %x", ok, preloaded.Commitment(), rootPage.Commitment())
	}
	// Runtime.preloadedRoot is the sole session-level preload cache; catalogflow.Client
	// must not retain a duplicate snapshot for unused LoadDirectory/AcquireDirectory paths.
	if _, seeded := receiver.Catalog().Snapshot(fixture.syntheticRoot); seeded {
		t.Fatal("catalogflow.Client unexpectedly cached a duplicate preloaded synthetic root")
	}

	// ResolveOrdinaryOutputShape resolves syntheticRoot with 0 wire RPCs (only child dir may be probed).
	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(fixture.share, fixture.syntheticRoot, rules)
	if err != nil {
		t.Fatal(err)
	}
	shape, err := receiver.ResolveOrdinaryOutputShape(context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1)
	if err != nil || shape.Kind() != ordinaryoutput.ShapeCompleteDirectory {
		t.Fatalf("ResolveOrdinaryOutputShape = (%v, %v)", shape.Kind(), err)
	}
	// Preloaded synthetic root must never be duplicated into one-shot prefetch,
	// neither by shape resolution nor by explicit recording (e.g. browse forceRefresh).
	receiver.RecordPrefetchedDirectory(fixture.syntheticRoot, []catalog.CatalogPage{preloaded})
	receiver.prefetchMu.Lock()
	prefetchedCount, prefetchedBytes := len(receiver.prefetchedDirs), receiver.prefetchedBytes
	receiver.prefetchMu.Unlock()
	if prefetchedCount != 0 || prefetchedBytes != 0 {
		t.Fatalf("preloaded syntheticRoot polluted prefetchedDirs: count=%d bytes=%d", prefetchedCount, prefetchedBytes)
	}

	// Non-root directories still record into one-shot prefetch normally.
	// DirectoryCachePreservePrefetch must preserve one-shot prefetch for non-root dirs
	// while DirectoryCacheConsumePrefetch consumes it with 0 RPCs.
	childFileEntry, err := catalog.NewFileEntry(fixture.fileID, "child.bin", 1, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	childPage, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.directoryID,
		Generation:    id16[catalog.DirectoryGeneration](16),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{childFileEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	deps, err := receiver.TransferDependencies()
	if err != nil {
		t.Fatal(err)
	}
	receiver.RecordPrefetchedDirectory(fixture.directoryID, []catalog.CatalogPage{childPage})
	liveChildCursor, err := deps.OpenDirectoryPagesWithPolicy(
		context.Background(), fixture.directoryID, catalog.PageReadOnDemand, DirectoryCachePreservePrefetch,
	)
	if err != nil {
		t.Fatalf("DirectoryCachePreservePrefetch(non-root) open err = %v", err)
	}
	_ = liveChildCursor.Close()
	consumedChildCursor, err := deps.OpenDirectoryPages(context.Background(), fixture.directoryID, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatalf("OpenDirectoryPages(non-root) err = %v", err)
	}
	consumedChildPage, hasChild, err := consumedChildCursor.Next(context.Background())
	if err != nil || !hasChild || consumedChildPage.Commitment() != childPage.Commitment() {
		t.Fatalf("OpenDirectoryPages(non-root) after preserve-prefetch open = (%v, %v)", hasChild, err)
	}
	_ = consumedChildCursor.Close()

	// Invalid DirectoryCachePolicy fails closed with ErrInvalidRequest.
	invalidPolicy := DirectoryCachePolicy(99)
	if !DirectoryCacheConsumePrefetch.Valid() || !DirectoryCachePreservePrefetch.Valid() || !DirectoryCacheBypass.Valid() || invalidPolicy.Valid() {
		t.Fatal("DirectoryCachePolicy.Valid returned unexpected result")
	}
	if _, err := deps.OpenDirectoryPagesWithPolicy(
		context.Background(), fixture.syntheticRoot, catalog.PageReadOnDemand, invalidPolicy,
	); !errors.Is(err, catalogflow.ErrInvalidRequest) {
		t.Fatalf("invalid DirectoryCachePolicy err = %v, want %v", err, catalogflow.ErrInvalidRequest)
	}

	// DirectoryCachePreservePrefetch and OpenDirectoryPages (DirectoryCacheConsumePrefetch)
	// both serve preloaded syntheticRoot with 0 RPCs.
	preserveCursor, err := deps.OpenDirectoryPagesWithPolicy(
		context.Background(), fixture.syntheticRoot, catalog.PageReadOnDemand, DirectoryCachePreservePrefetch,
	)
	if err != nil {
		t.Fatal(err)
	}
	preservePage, hasPreservePage, err := preserveCursor.Next(context.Background())
	if err != nil || !hasPreservePage || preservePage.Commitment() != rootPage.Commitment() {
		t.Fatalf("DirectoryCachePreservePrefetch(syntheticRoot) = (%v, %v)", hasPreservePage, err)
	}
	_ = preserveCursor.Close()
	cursor, err := deps.OpenDirectoryPages(context.Background(), fixture.syntheticRoot, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	page, hasPage, err := cursor.Next(context.Background())
	if err != nil || !hasPage || page.Commitment() != rootPage.Commitment() {
		t.Fatalf("OpenDirectoryPages(syntheticRoot) = (%v, %v)", hasPage, err)
	}
	_, more, err := cursor.Next(context.Background())
	if err != nil || more {
		t.Fatalf("unexpected second page: (%v, %v)", more, err)
	}
	_ = cursor.Close()

	if got := rootCatalogRequests.Load(); got != 0 {
		t.Fatalf("syntheticRoot LIST_CHILDREN RPC count = %d, want 0", got)
	}

	// DirectoryCacheBypass still hits the live sender (e.g. browse forceRefresh).
	liveCursor, err := deps.OpenDirectoryPagesWithPolicy(
		context.Background(), fixture.syntheticRoot, catalog.PageReadOnDemand, DirectoryCacheBypass,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasLive, err := liveCursor.Next(context.Background()); err != nil || !hasLive {
		t.Fatalf("DirectoryCacheBypass(syntheticRoot) = (%v, %v)", hasLive, err)
	}
	_ = liveCursor.Close()
	if got := rootCatalogRequests.Load(); got != 1 {
		t.Fatalf("after DirectoryCacheBypass, syntheticRoot RPC count = %d, want 1", got)
	}

	// BeginClose immediately releases the retained preloaded root reference.
	receiver.BeginClose()
	if _, ok := receiver.PreloadedRootPage(); ok {
		t.Fatal("PreloadedRootPage still returned true after BeginClose")
	}
}

func TestHandshakeRootPreloadOptOutAndUnsolicitedRejection(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)

	entry, err := catalog.NewDirectoryEntry(fixture.directoryID, "folder", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	_, rootPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](12),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	rootPreload, err := protocolsession.NewPreloadedRootCatalog(rootPayload.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	rootPreloadState, err := sendersession.RootCatalogPreloadReady(rootPreload)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("opt_out_omits_preload_and_keeps_177_byte_server_hello", func(t *testing.T) {
		var rootCatalogRequests atomic.Int32
		senderConfig := fixture.senderConfig
		senderConfig.RootCatalogPreload = rootPreloadState
		senderConfig.Catalog = sendersession.CatalogFactoryFunc(func() (*catalogflow.AddressedSenderService, error) {
			return catalogflow.NewAddressedSenderService(fixture.share, countingRootPageSource{
				root:    fixture.syntheticRoot,
				payload: rootPayload,
				counter: &rootCatalogRequests,
			})
		})
		senderFactory, err := sendersession.NewFactory(senderConfig)
		if err != nil {
			t.Fatal(err)
		}
		receiverConfig := fixture.receiverConfig
		receiverConfig.RootPreloadPolicy = RootPreloadOmit
		receiverFactory, err := NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}

		rawServer, rawClient := newMemoryChannelPair()
		serverCh := &firstFrameRecordingChannel{Channel: rawServer}
		clientCh := &firstFrameRecordingChannel{Channel: rawClient}
		defer serverCh.Close()
		defer clientCh.Close()

		accepted := make(chan struct {
			rt  *sendersession.Runtime
			err error
		}, 1)
		go func() {
			rt, acceptErr := senderFactory.Accept(t.Context(), serverCh)
			accepted <- struct {
				rt  *sendersession.Runtime
				err error
			}{rt, acceptErr}
		}()

		receiver, err := receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Close()
		serverRes := <-accepted
		if serverRes.err != nil {
			t.Fatal(serverRes.err)
		}
		defer serverRes.rt.Close()

		clientHello := clientCh.firstFrame()
		serverHello := serverCh.firstFrame()
		if len(clientHello) != protocolsession.ClientHelloSize || clientHello[5] != 0 {
			t.Fatalf("ClientHello len=%d flags=%#x, want len=%d flags=0",
				len(clientHello), clientHello[5], protocolsession.ClientHelloSize)
		}
		if len(serverHello) != protocolsession.ServerHelloHeaderSize {
			t.Fatalf("ServerHello len=%d, want header-only %d when receiver opted out",
				len(serverHello), protocolsession.ServerHelloHeaderSize)
		}
		if _, ok := receiver.PreloadedRootPage(); ok {
			t.Fatal("opted-out receiver unexpectedly populated PreloadedRootPage")
		}
		deps, err := receiver.TransferDependencies()
		if err != nil {
			t.Fatal(err)
		}
		cursor, err := deps.OpenDirectoryPages(t.Context(), fixture.syntheticRoot, catalog.PageReadOnDemand)
		if err != nil {
			t.Fatalf("live fallback OpenDirectoryPages err = %v", err)
		}
		page, hasPage, err := cursor.Next(t.Context())
		_ = cursor.Close()
		if err != nil || !hasPage || page.EntryCount() != 1 {
			t.Fatalf("live fallback OpenDirectoryPages = (%v, %d, %v)", hasPage, page.EntryCount(), err)
		}
		if got := rootCatalogRequests.Load(); got != 1 {
			t.Fatalf("opted-out syntheticRoot RPC count = %d, want 1", got)
		}
	})

	t.Run("unsolicited_preload_fails_closed", func(t *testing.T) {
		serverCh, clientCh := newMemoryChannelPair()
		defer serverCh.Close()
		defer clientCh.Close()

		served := make(chan error, 1)
		go func() {
			serve := func() error {
				encoded := <-serverCh.Recv()
				sender := fixture.senderConfig
				replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
				clientHello, err := replay.AcceptClientHello(encoded, sender.ShareInstance, sender.SessionAuthKey)
				if err != nil {
					return err
				}
				senderPriv, err := ecdh.X25519().NewPrivateKey(make([]byte, protocolsession.X25519KeyBytes))
				if err != nil {
					return err
				}
				serverHello, keys, err := protocolsession.SealServerHello(
					clientHello,
					make([]byte, protocolsession.HandshakeNonceBytes),
					senderPriv,
					1,
					sender.SenderPrivateKey,
					sender.SessionAuthKey,
					protocolsession.PreloadedRootCatalog{},
				)
				if err != nil {
					return err
				}
				keys.Destroy()
				// Append unsolicited preload bytes beyond the 177-byte header even though ClientHello had flags=0.
				unsolicited := append(serverHello.Encoded(), make([]byte, 32)...)
				return serverCh.Send(t.Context(), framechannel.Frame(unsolicited))
			}
			served <- serve()
		}()

		receiverConfig := fixture.receiverConfig
		receiverConfig.RootPreloadPolicy = RootPreloadOmit
		receiverFactory, err := NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}
		_, err = receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
		if serveErr := <-served; serveErr != nil {
			t.Fatal(serveErr)
		}
		var boundary *transferfault.BoundaryError
		if !errors.Is(err, protocolsession.ErrServerHelloMalformed) || !errors.As(err, &boundary) {
			t.Fatalf("Connect error = %v, want ErrServerHelloMalformed wrapped in BoundaryError", err)
		}
		if code, ok := boundary.Fault().SessionCode(); !ok || code != transferfault.SessionProtocol {
			t.Fatalf("fault = %v, want SessionProtocol", boundary.Fault())
		}
	})

	t.Run("invalid_root_preload_policy_fails_closed", func(t *testing.T) {
		invalid := RootPreloadPolicy(99)
		if !RootPreloadRequest.Valid() || !RootPreloadOmit.Valid() || invalid.Valid() {
			t.Fatal("RootPreloadPolicy.Valid returned unexpected result")
		}
		if !RootPreloadRequest.RequestsPreload() || RootPreloadOmit.RequestsPreload() || invalid.RequestsPreload() {
			t.Fatal("RootPreloadPolicy.RequestsPreload returned unexpected result")
		}
		receiverConfig := fixture.receiverConfig
		receiverConfig.RootPreloadPolicy = invalid
		if _, err := NewFactory(receiverConfig); !errors.Is(err, session.ErrRuntimeConfig) {
			t.Fatalf("NewFactory(invalid RootPreloadPolicy) err = %v, want %v", err, session.ErrRuntimeConfig)
		}
	})
}

type firstFrameRecordingChannel struct {
	framechannel.Channel
	mu    sync.Mutex
	first []byte
}

func (c *firstFrameRecordingChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	c.mu.Lock()
	if c.first == nil {
		c.first = bytes.Clone(frame)
	}
	c.mu.Unlock()
	return c.Channel.Send(ctx, frame)
}

func (c *firstFrameRecordingChannel) firstFrame() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.first)
}

func TestReceiverHandshakeRejectsAdversarialRootPreload(t *testing.T) {
	fixture := newVerticalFixture(t)
	folderEntry, err := catalog.NewDirectoryEntry(fixture.directoryID, "folder", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	_, validPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](6),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{folderEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, wrongDirPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.directoryID,
		Generation:    id16[catalog.DirectoryGeneration](7),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{folderEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, multiPagePayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](8),
		PageIndex:     0,
		PageCount:     2,
		Entries:       []catalog.Entry{folderEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	selfRefEntry, err := catalog.NewDirectoryEntry(fixture.syntheticRoot, "loop", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	_, selfRefPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](9),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{selfRefEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	failureRecord, err := catalogflow.NewDirectoryFailure(catalogflow.DirectoryFailure{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		AttemptID:     id16[catalog.ScanAttemptID](10),
		Code:          catalogflow.DirectoryCodePermission,
	})
	if err != nil {
		t.Fatal(err)
	}
	failurePayload, err := catalogflow.EncodeDirectoryFailure(failureRecord)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		preload    []byte
		tamperWire bool
		wantCause  error
	}{
		{"tampered_ciphertext", validPayload.Bytes(), true, protocolsession.ErrServerHelloPreloadAuth},
		{"malformed_cbor", []byte{0xff, 0x00, 0x01}, false, catalogflow.ErrWireObject},
		{"directory_failure_object", failurePayload, false, catalogflow.ErrUnverifiedObject},
		{"wrong_directory", wrongDirPayload.Bytes(), false, catalogflow.ErrObjectIdentity},
		{"multi_page_root", multiPagePayload.Bytes(), false, catalogflow.ErrObjectIdentity},
		{"self_referencing_root", selfRefPayload.Bytes(), false, catalogflow.ErrObjectIdentity},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverCh, clientCh := newMemoryChannelPair()
			defer serverCh.Close()
			defer clientCh.Close()

			served := make(chan error, 1)
			go func() {
				serve := func() error {
					encoded := <-serverCh.Recv()
					sender := fixture.senderConfig
					replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
					clientHello, err := replay.AcceptClientHello(encoded, sender.ShareInstance, sender.SessionAuthKey)
					if err != nil {
						return err
					}
					senderPriv, err := ecdh.X25519().NewPrivateKey(make([]byte, protocolsession.X25519KeyBytes))
					if err != nil {
						return err
					}
					preload, err := protocolsession.NewPreloadedRootCatalog(tc.preload)
					if err != nil {
						return err
					}
					serverHello, keys, err := protocolsession.SealServerHello(
						clientHello,
						make([]byte, protocolsession.HandshakeNonceBytes),
						senderPriv,
						1,
						sender.SenderPrivateKey,
						sender.SessionAuthKey,
						preload,
					)
					if err != nil {
						return err
					}
					keys.Destroy()
					frame := serverHello.Encoded()
					if tc.tamperWire {
						frame[len(frame)-1] ^= 0x01
					}
					return serverCh.Send(t.Context(), framechannel.Frame(frame))
				}
				served <- serve()
			}()

			receiverConfig := fixture.receiverConfig
			receiverConfig.RootPreloadPolicy = RootPreloadRequest
			receiverFactory, err := NewFactory(receiverConfig)
			if err != nil {
				t.Fatal(err)
			}
			_, err = receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
			if serveErr := <-served; serveErr != nil {
				t.Fatal(serveErr)
			}
			var boundary *transferfault.BoundaryError
			if !errors.Is(err, tc.wantCause) || !errors.As(err, &boundary) {
				t.Fatalf("Connect error = %v, want %v wrapped in BoundaryError", err, tc.wantCause)
			}
			if code, ok := boundary.Fault().SessionCode(); !ok || code != transferfault.SessionProtocol {
				t.Fatalf("fault = %v, want SessionProtocol", boundary.Fault())
			}
		})
	}
}

type countingRootPageSource struct {
	root    catalog.DirectoryID
	payload catalog.PagePayload
	counter *atomic.Int32
}

func (s countingRootPageSource) LoadPage(
	_ context.Context,
	request catalogflow.ListRequest,
	_ catalog.ScanProgressObserver,
) (catalogflow.PageResult, error) {
	if request.DirectoryID() != s.root {
		return catalogflow.PageResult{}, catalogflow.ErrObjectIdentity
	}
	s.counter.Add(1)
	return catalogflow.CatalogPageResult(s.payload), nil
}

func drainHandshakePreloadObservations(
	producer observationstream.Producer[sessionobs.ProtocolObservation],
	consumer observationstream.Consumer[sessionobs.ProtocolObservation],
) []sessionobs.HandshakeRootPreloadObserved {
	_ = producer.Complete()
	var events []sessionobs.HandshakeRootPreloadObserved
	for item := range consumer {
		if fact, ok := item.(sessionobs.HandshakeRootPreloadObserved); ok {
			events = append(events, fact)
		}
	}
	return events
}

func TestHandshakeRootPreloadEmitsStructuredProtocolObservations(t *testing.T) {
	const secretName = "private-root-folder-name"

	newRootPreload := func(t *testing.T, fixture *verticalFixture, gen byte) protocolsession.PreloadedRootCatalog {
		t.Helper()
		entry, err := catalog.NewDirectoryEntry(fixture.directoryID, secretName, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		_, payload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: fixture.share,
			DirectoryID:   fixture.syntheticRoot,
			Generation:    id16[catalog.DirectoryGeneration](gen),
			PageIndex:     0,
			PageCount:     1,
			Entries:       []catalog.Entry{entry},
		})
		if err != nil {
			t.Fatal(err)
		}
		preload, err := protocolsession.NewPreloadedRootCatalog(payload.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return preload
	}

	t.Run("admitted_emits_correlated_sender_and_receiver_facts_without_filenames", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		close(fixture.scanGate)
		preload := newRootPreload(t, fixture, 21)

		senderProd, senderCons, err := observationstream.New[sessionobs.ProtocolObservation](32)
		if err != nil {
			t.Fatal(err)
		}
		receiverProd, receiverCons, err := observationstream.New[sessionobs.ProtocolObservation](32)
		if err != nil {
			t.Fatal(err)
		}

		preloadState, err := sendersession.RootCatalogPreloadReady(preload)
		if err != nil {
			t.Fatal(err)
		}
		senderConfig := fixture.senderConfig
		senderConfig.RootCatalogPreload = preloadState
		senderConfig.ProtocolObservations = senderProd
		senderFactory, err := sendersession.NewFactory(senderConfig)
		if err != nil {
			t.Fatal(err)
		}
		receiverConfig := fixture.receiverConfig
		receiverConfig.RootPreloadPolicy = RootPreloadRequest
		receiverConfig.ProtocolObservations = receiverProd
		receiverFactory, err := NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}

		sender, receiver := connectVerticalPair(t, senderFactory, receiverFactory)
		sender.Close()
		receiver.Close()

		senderEvents := drainHandshakePreloadObservations(senderProd, senderCons)
		receiverEvents := drainHandshakePreloadObservations(receiverProd, receiverCons)
		if len(senderEvents) != 1 || len(receiverEvents) != 1 {
			t.Fatalf("events = (sender=%d, receiver=%d), want (1, 1)", len(senderEvents), len(receiverEvents))
		}
		wantCiphertext := uint32(preload.Len() + protocolsession.HandshakeRootPreloadTagBytes)
		se, re := senderEvents[0], receiverEvents[0]
		if se.Role != protocolsession.RoleSender || !se.Requested || se.Outcome != sessionobs.HandshakeRootPreloadSent ||
			se.CiphertextBytes != wantCiphertext || se.ProtocolSession.IsZero() || se.Lane.ID == 0 {
			t.Fatalf("sender event = %+v", se)
		}
		if re.Role != protocolsession.RoleReceiver || !re.Requested || re.Outcome != sessionobs.HandshakeRootPreloadAdmitted ||
			re.CiphertextBytes != wantCiphertext || !re.HasHandshakeRTT ||
			re.ProtocolSession != se.ProtocolSession || re.Lane != se.Lane {
			t.Fatalf("receiver event = %+v, sender=%+v", re, se)
		}
		for _, event := range []sessionobs.HandshakeRootPreloadObserved{se, re} {
			rec := event.DiagnosticRecord()
			raw, err := json.Marshal(rec.Payload())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), secretName) {
				t.Fatalf("diagnostic record leaked filename: %s", raw)
			}
		}
	})

	t.Run("opt_out_and_sender_omitted_record_distinct_reasons", func(t *testing.T) {
		exceedsLimitState, err := sendersession.RootCatalogPreloadOmitted(sendersession.RootCatalogPreloadExceedsLimit)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name            string
			preloadPolicy   RootPreloadPolicy
			senderPreload   sendersession.RootCatalogPreloadState
			wantSenderCause sessionobs.HandshakeRootPreloadOmissionReason
			wantRecvCause   sessionobs.HandshakeRootPreloadOmissionReason
		}{
			{
				name:            "opt_out",
				preloadPolicy:   RootPreloadOmit,
				senderPreload:   sendersession.RootCatalogPreloadState{},
				wantSenderCause: sessionobs.HandshakeRootPreloadOmissionNotRequested,
				wantRecvCause:   sessionobs.HandshakeRootPreloadOmissionNotRequested,
			},
			{
				name:            "sender_exceeds_limit",
				preloadPolicy:   RootPreloadRequest,
				senderPreload:   exceedsLimitState,
				wantSenderCause: sessionobs.HandshakeRootPreloadOmissionExceedsLimit,
				wantRecvCause:   sessionobs.HandshakeRootPreloadOmissionSenderOmitted,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fixture := newVerticalFixture(t)
				close(fixture.scanGate)

				senderProd, senderCons, err := observationstream.New[sessionobs.ProtocolObservation](32)
				if err != nil {
					t.Fatal(err)
				}
				receiverProd, receiverCons, err := observationstream.New[sessionobs.ProtocolObservation](32)
				if err != nil {
					t.Fatal(err)
				}

				senderConfig := fixture.senderConfig
				senderConfig.RootCatalogPreload = tc.senderPreload
				senderConfig.ProtocolObservations = senderProd
				senderFactory, err := sendersession.NewFactory(senderConfig)
				if err != nil {
					t.Fatal(err)
				}
				receiverConfig := fixture.receiverConfig
				receiverConfig.RootPreloadPolicy = tc.preloadPolicy
				receiverConfig.ProtocolObservations = receiverProd
				receiverFactory, err := NewFactory(receiverConfig)
				if err != nil {
					t.Fatal(err)
				}

				sender, receiver := connectVerticalPair(t, senderFactory, receiverFactory)
				sender.Close()
				receiver.Close()

				senderEvents := drainHandshakePreloadObservations(senderProd, senderCons)
				receiverEvents := drainHandshakePreloadObservations(receiverProd, receiverCons)
				if len(senderEvents) != 1 || len(receiverEvents) != 1 {
					t.Fatalf("events = (sender=%d, receiver=%d), want (1, 1)", len(senderEvents), len(receiverEvents))
				}
				se, re := senderEvents[0], receiverEvents[0]
				if se.Outcome != sessionobs.HandshakeRootPreloadOmitted || se.OmissionReason != tc.wantSenderCause || se.CiphertextBytes != 0 {
					t.Fatalf("sender omitted event = %+v, want reason %v", se, tc.wantSenderCause)
				}
				if re.Outcome != sessionobs.HandshakeRootPreloadOmitted || re.OmissionReason != tc.wantRecvCause ||
					re.CiphertextBytes != 0 || re.ProtocolSession != se.ProtocolSession {
					t.Fatalf("receiver omitted event = %+v, want reason %v", re, tc.wantRecvCause)
				}
			})
		}
	})

	t.Run("rejected_branches_classify_and_correlate_authenticated_preload_failures", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		close(fixture.scanGate)
		validPreload := newRootPreload(t, fixture, 22)
		deriveSessionID := func(clientBytes, serverHeader []byte) protocolsession.ProtocolSessionID {
			transcript := sha256.Sum256(append(append([]byte(nil), clientBytes...), serverHeader...))
			digest := sha256.Sum256(append([]byte("windshare/v2 protocol-session\x00"), transcript[:]...))
			var id protocolsession.ProtocolSessionID
			copy(id[:], digest[:len(id)])
			return id
		}

		cases := []struct {
			name            string
			preloadPolicy   RootPreloadPolicy
			buildFrame      func(t *testing.T, clientBytes []byte) ([]byte, protocolsession.ProtocolSessionID)
			wantReason      sessionobs.HandshakeRootPreloadFailureReason
			wantCipherBytes bool
		}{
			{
				name:          "unsolicited",
				preloadPolicy: RootPreloadOmit,
				buildFrame: func(t *testing.T, clientBytes []byte) ([]byte, protocolsession.ProtocolSessionID) {
					sender := fixture.senderConfig
					clientDigest := sha256.Sum256(clientBytes)
					body := make([]byte, protocolsession.ServerHelloBodySize)
					copy(body[:4], "WS2S")
					body[4] = protocolsession.WireVersion
					copy(body[5:37], clientDigest[:])
					senderPriv, _ := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x33}, protocolsession.X25519KeyBytes))
					copy(body[69:101], senderPriv.PublicKey().Bytes())
					binary.BigEndian.PutUint32(body[101:105], 1)
					binary.BigEndian.PutUint32(body[105:109], 0)
					preloadLen := uint32(32)
					binary.BigEndian.PutUint32(body[109:113], preloadLen)
					digest := sha256.Sum256(body)
					sig := ed25519.Sign(sender.SenderPrivateKey, append([]byte("windshare/v2 server-hello\x00"), digest[:]...))
					header := append(body, sig...)
					frame := append(append([]byte(nil), header...), make([]byte, preloadLen)...)
					return frame, deriveSessionID(clientBytes, header)
				},
				wantReason:      sessionobs.HandshakeRootPreloadFailureUnsolicited,
				wantCipherBytes: true,
			},
			{
				name:          "invalid_length",
				preloadPolicy: RootPreloadRequest,
				buildFrame: func(t *testing.T, clientBytes []byte) ([]byte, protocolsession.ProtocolSessionID) {
					sender := fixture.senderConfig
					replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
					clientHello, err := replay.AcceptClientHello(clientBytes, sender.ShareInstance, sender.SessionAuthKey)
					if err != nil {
						t.Fatal(err)
					}
					senderPriv, _ := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x44}, protocolsession.X25519KeyBytes))
					serverHello, keys, err := protocolsession.SealServerHello(
						clientHello, make([]byte, protocolsession.HandshakeNonceBytes), senderPriv, 1,
						sender.SenderPrivateKey, sender.SessionAuthKey, validPreload,
					)
					if err != nil {
						t.Fatal(err)
					}
					sessionID := keys.ProtocolSessionID()
					keys.Destroy()
					// Strip ciphertext so declared length disagrees with wire frame length.
					return serverHello.SignedHeader(), sessionID
				},
				wantReason:      sessionobs.HandshakeRootPreloadFailureInvalidLength,
				wantCipherBytes: false,
			},
			{
				name:          "auth_failed",
				preloadPolicy: RootPreloadRequest,
				buildFrame: func(t *testing.T, clientBytes []byte) ([]byte, protocolsession.ProtocolSessionID) {
					sender := fixture.senderConfig
					replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
					clientHello, err := replay.AcceptClientHello(clientBytes, sender.ShareInstance, sender.SessionAuthKey)
					if err != nil {
						t.Fatal(err)
					}
					senderPriv, _ := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x55}, protocolsession.X25519KeyBytes))
					serverHello, keys, err := protocolsession.SealServerHello(
						clientHello, make([]byte, protocolsession.HandshakeNonceBytes), senderPriv, 1,
						sender.SenderPrivateKey, sender.SessionAuthKey, validPreload,
					)
					if err != nil {
						t.Fatal(err)
					}
					sessionID := keys.ProtocolSessionID()
					keys.Destroy()
					frame := serverHello.Encoded()
					frame[len(frame)-1] ^= 0xff
					return frame, sessionID
				},
				wantReason:      sessionobs.HandshakeRootPreloadFailureAuth,
				wantCipherBytes: true,
			},
			{
				name:          "catalog_invalid",
				preloadPolicy: RootPreloadRequest,
				buildFrame: func(t *testing.T, clientBytes []byte) ([]byte, protocolsession.ProtocolSessionID) {
					sender := fixture.senderConfig
					replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
					clientHello, err := replay.AcceptClientHello(clientBytes, sender.ShareInstance, sender.SessionAuthKey)
					if err != nil {
						t.Fatal(err)
					}
					senderPriv, _ := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x66}, protocolsession.X25519KeyBytes))
					badPreload, err := protocolsession.NewPreloadedRootCatalog([]byte{0xff, 0x00, 0x01})
					if err != nil {
						t.Fatal(err)
					}
					serverHello, keys, err := protocolsession.SealServerHello(
						clientHello, make([]byte, protocolsession.HandshakeNonceBytes), senderPriv, 1,
						sender.SenderPrivateKey, sender.SessionAuthKey, badPreload,
					)
					if err != nil {
						t.Fatal(err)
					}
					sessionID := keys.ProtocolSessionID()
					keys.Destroy()
					return serverHello.Encoded(), sessionID
				},
				wantReason:      sessionobs.HandshakeRootPreloadFailureCatalog,
				wantCipherBytes: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				serverCh, clientCh := newMemoryChannelPair()
				defer serverCh.Close()
				defer clientCh.Close()

				type servedResult struct {
					sessionID protocolsession.ProtocolSessionID
					err       error
				}
				served := make(chan servedResult, 1)
				go func() {
					encoded := <-serverCh.Recv()
					frame, sessionID := tc.buildFrame(t, encoded)
					served <- servedResult{sessionID: sessionID, err: serverCh.Send(t.Context(), framechannel.Frame(frame))}
				}()

				prod, cons, err := observationstream.New[sessionobs.ProtocolObservation](16)
				if err != nil {
					t.Fatal(err)
				}
				receiverConfig := fixture.receiverConfig
				receiverConfig.RootPreloadPolicy = tc.preloadPolicy
				receiverConfig.ProtocolObservations = prod
				receiverFactory, err := NewFactory(receiverConfig)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay); err == nil {
					t.Fatal("Connect unexpectedly succeeded")
				}
				result := <-served
				if result.err != nil {
					t.Fatal(result.err)
				}

				events := drainHandshakePreloadObservations(prod, cons)
				if len(events) != 1 {
					t.Fatalf("events = %d, want 1", len(events))
				}
				event := events[0]
				if event.Outcome != sessionobs.HandshakeRootPreloadRejected || event.FailureReason != tc.wantReason {
					t.Fatalf("event = %+v, want rejected/%v", event, tc.wantReason)
				}
				if (event.CiphertextBytes > 0) != tc.wantCipherBytes {
					t.Fatalf("ciphertext_bytes = %d, want present=%v", event.CiphertextBytes, tc.wantCipherBytes)
				}
				rec := event.DiagnosticRecord()
				if !rec.Correlation().Present() || !event.ProtocolSession.Equal(result.sessionID) || event.Lane != (session.LaneIdentity{ID: 1, Epoch: 0}) {
					t.Fatalf("correlation = (%+v, %x, %+v), want sender %x lane {1 0}", rec.Correlation(), event.ProtocolSession, event.Lane, result.sessionID)
				}
			})
		}

		// Tampering rootPreloadLen in an unsigned/mutated header must fail signature
		// verification without emitting a misleading handshake_root_preload rejection.
		for _, tc := range []struct {
			name          string
			policy        RootPreloadPolicy
			appendGarbage bool
		}{
			{"tampered_unsolicited_header", RootPreloadOmit, true},
			{"tampered_length_header", RootPreloadRequest, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				serverCh, clientCh := newMemoryChannelPair()
				defer serverCh.Close()
				defer clientCh.Close()
				served := make(chan error, 1)
				go func() {
					encoded := <-serverCh.Recv()
					sender := fixture.senderConfig
					replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
					clientHello, err := replay.AcceptClientHello(encoded, sender.ShareInstance, sender.SessionAuthKey)
					if err != nil {
						served <- err
						return
					}
					senderPriv, _ := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x77}, protocolsession.X25519KeyBytes))
					serverHello, keys, err := protocolsession.SealServerHello(
						clientHello, make([]byte, protocolsession.HandshakeNonceBytes), senderPriv, 1,
						sender.SenderPrivateKey, sender.SessionAuthKey, protocolsession.PreloadedRootCatalog{},
					)
					if err != nil {
						served <- err
						return
					}
					keys.Destroy()
					frame := serverHello.SignedHeader()
					binary.BigEndian.PutUint32(frame[protocolsession.ServerHelloBodySize-4:protocolsession.ServerHelloBodySize], 32)
					if tc.appendGarbage {
						frame = append(frame, make([]byte, 32)...)
					}
					served <- serverCh.Send(t.Context(), framechannel.Frame(frame))
				}()
				prod, cons, err := observationstream.New[sessionobs.ProtocolObservation](16)
				if err != nil {
					t.Fatal(err)
				}
				receiverConfig := fixture.receiverConfig
				receiverConfig.RootPreloadPolicy = tc.policy
				receiverConfig.ProtocolObservations = prod
				receiverFactory, err := NewFactory(receiverConfig)
				if err != nil {
					t.Fatal(err)
				}
				_, err = receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
				if serveErr := <-served; serveErr != nil {
					t.Fatal(serveErr)
				}
				if !errors.Is(err, protocolsession.ErrServerHelloSignature) {
					t.Fatalf("Connect err = %v, want ErrServerHelloSignature", err)
				}
				if events := drainHandshakePreloadObservations(prod, cons); len(events) != 0 {
					t.Fatalf("tampered header emitted %d preload observations, want 0", len(events))
				}
			})
		}
	})

	t.Run("post_handshake_connect_failure_omits_admitted_observation", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		close(fixture.scanGate)
		preload := newRootPreload(t, fixture, 25)
		clientCh, serverCh := newMemoryChannelPair()
		defer serverCh.Close()
		defer clientCh.Close()
		served := make(chan error, 1)
		go func() {
			encoded := <-serverCh.Recv()
			sender := fixture.senderConfig
			replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
			clientHello, err := replay.AcceptClientHello(encoded, sender.ShareInstance, sender.SessionAuthKey)
			if err != nil {
				served <- err
				return
			}
			senderPriv, _ := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x79}, protocolsession.X25519KeyBytes))
			serverHello, keys, err := protocolsession.SealServerHello(
				clientHello, make([]byte, protocolsession.HandshakeNonceBytes), senderPriv, 1,
				sender.SenderPrivateKey, sender.SessionAuthKey, preload,
			)
			if err != nil {
				served <- err
				return
			}
			keys.Destroy()
			served <- serverCh.Send(t.Context(), framechannel.Frame(serverHello.Encoded()))
		}()
		prod, cons, err := observationstream.New[sessionobs.ProtocolObservation](16)
		if err != nil {
			t.Fatal(err)
		}
		receiverConfig := fixture.receiverConfig
		receiverConfig.RootPreloadPolicy = RootPreloadRequest
		receiverConfig.ProtocolObservations = prod
		receiverFactory, err := NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}
		_, err = receiverFactory.Connect(t.Context(), clientCh, transferlanes.Route(99))
		if serveErr := <-served; serveErr != nil {
			t.Fatal(serveErr)
		}
		if !errors.Is(err, transferlanes.ErrInvalid) {
			t.Fatalf("Connect err = %v, want %v", err, transferlanes.ErrInvalid)
		}
		if events := drainHandshakePreloadObservations(prod, cons); len(events) != 0 {
			t.Fatalf("failed post-handshake Connect emitted %d preload observations, want 0", len(events))
		}
	})

	t.Run("invalid_sender_preload_config", func(t *testing.T) {
		if _, err := sendersession.RootCatalogPreloadOmitted(sendersession.RootCatalogPreloadOmission(99)); !errors.Is(err, session.ErrRuntimeConfig) {
			t.Fatalf("invalid sender omission err = %v, want ErrRuntimeConfig", err)
		}
		if _, err := sendersession.RootCatalogPreloadReady(protocolsession.PreloadedRootCatalog{}); !errors.Is(err, session.ErrRuntimeConfig) {
			t.Fatalf("empty ready preload err = %v, want ErrRuntimeConfig", err)
		}
	})
}
