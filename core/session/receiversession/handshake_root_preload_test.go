package receiversession

import (
	"context"
	"crypto/ecdh"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/catalogflow"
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
	senderConfig := fixture.senderConfig
	senderConfig.RootCatalogPreload = rootPayload.Bytes()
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

	sender, receiver := connectVerticalPair(t, senderFactory, fixture.receiverFactory)
	defer sender.Close()
	defer receiver.Close()

	preloaded, ok := receiver.PreloadedRootPage()
	if !ok || preloaded.Commitment() != rootPage.Commitment() {
		t.Fatalf("PreloadedRootPage = (%v, %v), want commitment %x", ok, preloaded.Commitment(), rootPage.Commitment())
	}

	// LoadDirectory and AcquireDirectory hit seeded cache with 0 wire RPCs.
	snap, err := receiver.Catalog().LoadDirectory(context.Background(), fixture.syntheticRoot)
	if err != nil || snap.EntryCount() != 1 {
		t.Fatalf("LoadDirectory(syntheticRoot) = (%d, %v)", snap.EntryCount(), err)
	}
	acquired, release, err := receiver.Catalog().AcquireDirectory(context.Background(), fixture.syntheticRoot)
	release()
	if err != nil || acquired.EntryCount() != 1 {
		t.Fatalf("AcquireDirectory(syntheticRoot) = (%d, %v)", acquired.EntryCount(), err)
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

	// TransferDependencies.OpenDirectoryPages also serves preloaded syntheticRoot with 0 RPCs.
	deps, err := receiver.TransferDependencies()
	if err != nil {
		t.Fatal(err)
	}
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

	// OpenDirectoryPagesLive still hits the live sender (e.g. forceRefresh).
	liveCursor, err := deps.OpenDirectoryPagesLive(context.Background(), fixture.syntheticRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasLive, err := liveCursor.Next(context.Background()); err != nil || !hasLive {
		t.Fatalf("OpenDirectoryPagesLive(syntheticRoot) = (%v, %v)", hasLive, err)
	}
	_ = liveCursor.Close()
	if got := rootCatalogRequests.Load(); got != 1 {
		t.Fatalf("after OpenDirectoryPagesLive, syntheticRoot RPC count = %d, want 1", got)
	}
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
					serverHello, keys, err := protocolsession.SealServerHello(
						clientHello,
						make([]byte, protocolsession.HandshakeNonceBytes),
						senderPriv,
						1,
						sender.SenderPrivateKey,
						sender.SessionAuthKey,
						tc.preload,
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

			_, err := fixture.receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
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
