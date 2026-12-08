package receiversession

import (
	"context"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/session/sendersession"
)

func TestRecordPrefetchedDirectoryRejectsSplicedAndMismatchedChains(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)
	senderFactory, err := sendersession.NewFactory(fixture.senderConfig)
	if err != nil {
		t.Fatal(err)
	}
	receiverFactory, err := NewFactory(fixture.receiverConfig)
	if err != nil {
		t.Fatal(err)
	}
	sender, receiver := connectVerticalPair(t, senderFactory, receiverFactory)
	defer sender.Close()
	defer receiver.Close()

	gen := id16[catalog.DirectoryGeneration](0x41)
	makePrefetchPage := func(
		share catalog.ShareInstance,
		dir catalog.DirectoryID,
		pageIndex, pageCount uint32,
		prev catalog.PageCommitment,
		name string,
		size uint64,
		omitted uint64,
	) catalog.CatalogPage {
		t.Helper()
		fid := id16[catalog.FileID](byte(0x80 + pageIndex))
		entry, err := catalog.NewFileEntry(fid, name, size, catalog.ModifiedTime{})
		if err != nil {
			t.Fatalf("NewFileEntry: %v", err)
		}
		page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: share,
			DirectoryID:   dir,
			Generation:    gen,
			PageIndex:     pageIndex,
			PageCount:     pageCount,
			Previous:      prev,
			Entries:       []catalog.Entry{entry},
			OmittedCount:  omitted,
		})
		if err != nil {
			t.Fatalf("NewCatalogPage: %v", err)
		}
		return page
	}

	p0A := makePrefetchPage(fixture.share, fixture.directoryID, 0, 2, catalog.PageCommitment{}, "a-000.bin", 10, 0)
	p1A := makePrefetchPage(fixture.share, fixture.directoryID, 1, 2, p0A.Commitment(), "b-001.bin", 20, 0)
	p0B := makePrefetchPage(fixture.share, fixture.directoryID, 0, 2, catalog.PageCommitment{}, "a-000.bin", 99, 0)
	p1WrongOmitted := makePrefetchPage(fixture.share, fixture.directoryID, 1, 2, p0A.Commitment(), "b-001.bin", 20, 1)
	wrongShare := makePrefetchPage(id16[catalog.ShareInstance](0xee), fixture.directoryID, 0, 1, catalog.PageCommitment{}, "a-000.bin", 10, 0)
	wrongDir := makePrefetchPage(fixture.share, id16[catalog.DirectoryID](0xef), 0, 1, catalog.PageCommitment{}, "a-000.bin", 10, 0)

	cases := []struct {
		name  string
		pages []catalog.CatalogPage
	}{
		{"spliced-fork-chain", []catalog.CatalogPage{p0B, p1A}},
		{"omitted-count-mismatch", []catalog.CatalogPage{p0A, p1WrongOmitted}},
		{"missing-prefix-page", []catalog.CatalogPage{p1A}},
		{"wrong-share-instance", []catalog.CatalogPage{wrongShare}},
		{"wrong-directory-id", []catalog.CatalogPage{wrongDir}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			receiver.RecordPrefetchedDirectory(fixture.directoryID, tc.pages)
			if pages, ok := receiver.takePrefetchedDirectory(fixture.directoryID); ok {
				t.Fatalf("%s unexpectedly stored %d prefetched pages", tc.name, len(pages))
			}
		})
	}

	// Valid complete chain still records and serves via OpenDirectoryPages.
	receiver.RecordPrefetchedDirectory(fixture.directoryID, []catalog.CatalogPage{p0A, p1A})
	deps, err := receiver.TransferDependencies()
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := deps.OpenDirectoryPages(context.Background(), fixture.directoryID, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatalf("OpenDirectoryPages: %v", err)
	}
	defer func() { _ = cursor.Close() }()
	got0, ok0, err := cursor.Next(context.Background())
	if err != nil || !ok0 || got0.Commitment() != p0A.Commitment() {
		t.Fatalf("prefetched page 0 = (%v, %v)", ok0, err)
	}
	got1, ok1, err := cursor.Next(context.Background())
	if err != nil || !ok1 || got1.Commitment() != p1A.Commitment() {
		t.Fatalf("prefetched page 1 = (%v, %v)", ok1, err)
	}
}
