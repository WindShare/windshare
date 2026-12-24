package liveshare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type preloadCounter struct{ sent atomic.Int32 }

func (*preloadCounter) BeginRequest() bool { return true }
func (*preloadCounter) EndRequest()        {}
func (p *preloadCounter) EndRootPreload(delivered bool) {
	if delivered {
		p.sent.Add(1)
	}
}

func TestPreparedSenderPreloadsSinglePageSyntheticRootAndFallsBackWhenMultiPage(t *testing.T) {
	t.Run("single_folder_preloads_synthetic_root", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "photos")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
		sender, err := PrepareSender(context.Background(), SenderConfig{
			CatalogBudget:    testCatalogBudget(),
			CacheBudget:      testCacheBudget(),
			RevisionCapacity: newTestRevisionCapacity(t),
			Source:           testFileSource([]string{root}),
			Relays:           []string{"ws://127.0.0.1:8484"},
			ChunkSize:        catalog.MinChunkSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sender.Close() })

		// Zero-value RootPreloadPolicy defaults to requesting root preload.
		receiver, err := PrepareReceiver(ReceiverConfig{
			Capacity:         testReceiveCapacity(t),
			Capability:       sender.Capability(),
			DescriptorObject: sender.Registration().Descriptor,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(receiver.Close)

		access := &preloadCounter{}
		rtConfig := testRuntimeFactoryConfig(&testTerminalConnectivity{})
		rtConfig.AccessActivity = access
		senderFactory, err := sender.NewRuntimeFactory(rtConfig)
		if err != nil {
			t.Fatal(err)
		}
		senderCh, receiverCh := newFacadeChannelPair()
		defer senderCh.Close()
		defer receiverCh.Close()

		accepted := make(chan error, 1)
		go func() {
			rt, acceptErr := senderFactory.Accept(context.Background(), senderCh)
			if rt != nil {
				t.Cleanup(rt.Close)
			}
			accepted <- acceptErr
		}()

		receiverRT, err := receiver.Connect(context.Background(), receiverCh, transferlanes.RouteRelay)
		if err != nil {
			t.Fatal(err)
		}
		defer receiverRT.Close()
		if acceptErr := <-accepted; acceptErr != nil {
			t.Fatal(acceptErr)
		}

		page, ok := receiverRT.PreloadedRootPage()
		if !ok {
			t.Fatal("single-folder share did not preload synthetic root in ServerHello")
		}
		if access.sent.Load() != 1 {
			t.Fatal("delivered root preload did not count as a single visit")
		}
		entries := page.Entries()
		if len(entries) != 1 || entries[0].Name() != "photos" {
			t.Fatalf("preloaded synthetic root entries = %+v, want [photos]", entries)
		}
	})

	t.Run("multi_page_synthetic_root_omits_preload_and_falls_back_to_list_children", func(t *testing.T) {
		dir := t.TempDir()
		paths := make([]string, 0, catalog.MaxCatalogPageEntries+1)
		for i := range catalog.MaxCatalogPageEntries + 1 {
			p := filepath.Join(dir, fmt.Sprintf("f-%03d.txt", i))
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, p)
		}
		sender, err := PrepareSender(context.Background(), SenderConfig{
			CatalogBudget:    testCatalogBudget(),
			CacheBudget:      testCacheBudget(),
			RevisionCapacity: newTestRevisionCapacity(t),
			Source:           testFileSource(paths),
			Relays:           []string{"ws://127.0.0.1:8484"},
			ChunkSize:        catalog.MinChunkSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sender.Close() })

		receiver, err := PrepareReceiver(ReceiverConfig{
			Capacity:          testReceiveCapacity(t),
			Capability:        sender.Capability(),
			DescriptorObject:  sender.Registration().Descriptor,
			RootPreloadPolicy: receiversession.RootPreloadRequest,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(receiver.Close)

		senderProd, senderCons, err := observationstream.New[sessionobs.ProtocolObservation](16)
		if err != nil {
			t.Fatal(err)
		}
		rtConfig := testRuntimeFactoryConfig(&testTerminalConnectivity{})
		access := &preloadCounter{}
		rtConfig.AccessActivity = access
		rtConfig.ProtocolObservations = senderProd
		senderFactory, err := sender.NewRuntimeFactory(rtConfig)
		if err != nil {
			t.Fatal(err)
		}
		senderCh, receiverCh := newFacadeChannelPair()
		defer senderCh.Close()
		defer receiverCh.Close()

		accepted := make(chan error, 1)
		go func() {
			rt, acceptErr := senderFactory.Accept(context.Background(), senderCh)
			if rt != nil {
				t.Cleanup(rt.Close)
			}
			accepted <- acceptErr
		}()

		receiverRT, err := receiver.Connect(context.Background(), receiverCh, transferlanes.RouteRelay)
		if err != nil {
			t.Fatal(err)
		}
		defer receiverRT.Close()
		if acceptErr := <-accepted; acceptErr != nil {
			t.Fatal(acceptErr)
		}

		if _, ok := receiverRT.PreloadedRootPage(); ok {
			t.Fatal("multi-page synthetic root unexpectedly attached a handshake preload")
		}
		if access.sent.Load() != 0 {
			t.Fatal("omitted root preload counted as a visit")
		}
		_ = senderProd.Complete()
		var observedMultiPage bool
		for item := range senderCons {
			if fact, ok := item.(sessionobs.HandshakeRootPreloadObserved); ok {
				if fact.Outcome == sessionobs.HandshakeRootPreloadOmitted &&
					fact.OmissionReason == sessionobs.HandshakeRootPreloadOmissionMultiPage &&
					fact.Requested && fact.ProtocolSession == receiverRT.ProtocolSessionID() {
					observedMultiPage = true
				}
			}
		}
		if !observedMultiPage {
			t.Fatal("sender did not record multi_page omission reason for multi-page synthetic root")
		}
		snap, err := receiverRT.Catalog().LoadDirectory(context.Background(), receiverRT.Descriptor().SyntheticRoot())
		if err != nil {
			t.Fatalf("fallback LoadDirectory failed: %v", err)
		}
		if snap.EntryCount() != uint64(len(paths)) || snap.PageCount() != 2 {
			t.Fatalf("fallback snapshot = (entries=%d, pages=%d), want (%d, 2)", snap.EntryCount(), snap.PageCount(), len(paths))
		}
	})

	t.Run("single_page_over_16kib_records_exceeds_limit_omission", func(t *testing.T) {
		shareInstance, err := catalog.ShareInstanceFromBytes([]byte("0123456789abcdef"))
		if err != nil {
			t.Fatal(err)
		}
		syntheticRoot, err := catalog.DirectoryIDFromBytes([]byte("fedcba9876543210"))
		if err != nil {
			t.Fatal(err)
		}
		generation, err := catalog.DirectoryGenerationFromBytes([]byte("1122334455667788"))
		if err != nil {
			t.Fatal(err)
		}
		shareBudget, err := catalog.NewBudgetAccount("test-share", catalog.DefaultShareBudgetLimits())
		if err != nil {
			t.Fatal(err)
		}
		startupBudget, err := catalog.NewBudgetAccount("test-startup", catalog.DefaultSessionBudgetLimits())
		if err != nil {
			t.Fatal(err)
		}
		store, err := catalog.NewCatalogStore(catalog.StoreConfig{
			ShareInstance:  shareInstance,
			ProcessBudget:  testCatalogBudget(),
			ShareBudget:    shareBudget,
			FailureEncoder: catalogflow.CatalogFailureEncoder{},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		// 180 entries with 100-byte names fit on a single page (<256 entries)
		// while exceeding the 16 KiB handshake root preload wire ceiling.
		const entryCount = 180
		roots := make([]catalog.NodeRecord, 0, entryCount)
		for i := range entryCount {
			var raw [catalog.IdentityBytes]byte
			raw[0] = byte(i + 1)
			raw[1] = 0x77
			dirID, err := catalog.DirectoryIDFromBytes(raw[:])
			if err != nil {
				t.Fatal(err)
			}
			ref, err := catalog.NewSourceReference(fmt.Appendf(nil, "ref-%d", i))
			if err != nil {
				t.Fatal(err)
			}
			srcID, err := catalog.NewSourceIdentity(fmt.Appendf(nil, "src-%d", i))
			if err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("d-%03d-%s", i, strings.Repeat("a", 92))
			rec, err := catalog.NewDirectoryNodeRecord(dirID, syntheticRoot, name, ref, srcID, catalog.ModifiedTime{})
			if err != nil {
				t.Fatal(err)
			}
			roots = append(roots, rec)
		}
		commit, err := catalog.NewSyntheticRootCommit(catalog.SyntheticRootCommitSpec{
			ShareInstance: shareInstance,
			SyntheticRoot: syntheticRoot,
			Generation:    generation,
			SelectedRoots: roots,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CommitSyntheticRoot(context.Background(), commit, startupBudget); err != nil {
			t.Fatal(err)
		}
		preloadState, err := extractHandshakeRootPreload(context.Background(), store, syntheticRoot)
		if err != nil {
			t.Fatal(err)
		}
		omission, omitted := preloadState.Omission()
		if preloadState.Present() || !omitted || omission != sendersession.RootCatalogPreloadExceedsLimit {
			t.Fatalf("extractHandshakeRootPreload = (present=%v, omission=%v, omitted=%v), want (false, exceeds_limit, true)", preloadState.Present(), omission, omitted)
		}
	})

	t.Run("invalid_root_preload_policy_fails_closed", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "file.txt")
		if err := os.WriteFile(root, []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
		sender, err := PrepareSender(context.Background(), SenderConfig{
			CatalogBudget:    testCatalogBudget(),
			CacheBudget:      testCacheBudget(),
			RevisionCapacity: newTestRevisionCapacity(t),
			Source:           testFileSource([]string{root}),
			Relays:           []string{"ws://127.0.0.1:8484"},
			ChunkSize:        catalog.MinChunkSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sender.Close() })

		_, err = PrepareReceiver(ReceiverConfig{
			Capacity:          testReceiveCapacity(t),
			Capability:        sender.Capability(),
			DescriptorObject:  sender.Registration().Descriptor,
			RootPreloadPolicy: receiversession.RootPreloadPolicy(99),
		})
		if !errors.Is(err, session.ErrRuntimeConfig) {
			t.Fatalf("PrepareReceiver(invalid RootPreloadPolicy) err = %v, want %v", err, session.ErrRuntimeConfig)
		}
	})
}
