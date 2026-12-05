package liveshare

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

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

		receiver, err := PrepareReceiver(ReceiverConfig{
			Capacity:           testReceiveCapacity(t),
			Capability:         sender.Capability(),
			DescriptorObject:   sender.Registration().Descriptor,
			RequestRootPreload: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(receiver.Close)

		senderFactory, err := sender.NewRuntimeFactory(testRuntimeFactoryConfig(&testTerminalConnectivity{}))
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
			Capacity:           testReceiveCapacity(t),
			Capability:         sender.Capability(),
			DescriptorObject:   sender.Registration().Descriptor,
			RequestRootPreload: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(receiver.Close)

		senderFactory, err := sender.NewRuntimeFactory(testRuntimeFactoryConfig(&testTerminalConnectivity{}))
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
		snap, err := receiverRT.Catalog().LoadDirectory(context.Background(), receiverRT.Descriptor().SyntheticRoot())
		if err != nil {
			t.Fatalf("fallback LoadDirectory failed: %v", err)
		}
		if snap.EntryCount() != uint64(len(paths)) || snap.PageCount() != 2 {
			t.Fatalf("fallback snapshot = (entries=%d, pages=%d), want (%d, 2)", snap.EntryCount(), snap.PageCount(), len(paths))
		}
	})
}
