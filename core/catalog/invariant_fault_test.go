package catalog

import (
	"errors"
	"math"
	"testing"
)

func TestCatalogCodecRejectsHostileWirePages(t *testing.T) {
	parent := idValue[DirectoryID](110)
	file, _ := scannedFile(t, 111, "file", 1).nodeRecord(parent)
	_, validPage, err := NewCatalogPage(CatalogPageSpec{
		ShareInstance: idValue[ShareInstance](1), DirectoryID: parent,
		Generation: idValue[DirectoryGeneration](113), PageCount: 1, Entries: []Entry{file.Entry()},
	})
	if err != nil {
		t.Fatal(err)
	}
	var stored wireCatalogPage
	if err := pageWireDec.Unmarshal(validPage.Bytes(), &stored); err != nil {
		t.Fatal(err)
	}
	pageMutations := map[string]func(*wireCatalogPage){
		"schema":                func(value *wireCatalogPage) { value.Schema++ },
		"identity":              func(value *wireCatalogPage) { value.Share = nil },
		"zero-page-count":       func(value *wireCatalogPage) { value.PageCount = 0 },
		"overflow-page-count":   func(value *wireCatalogPage) { value.PageCount = MaxDirectoryEntries + 1 },
		"overflow-omitted":      func(value *wireCatalogPage) { value.Omitted = MaxDirectoryEntries + 1 },
		"entries-plus-omitted":  func(value *wireCatalogPage) { value.Omitted = MaxDirectoryEntries },
		"index-out-of-range":    func(value *wireCatalogPage) { value.Index = 1 },
		"entry":                 func(value *wireCatalogPage) { value.Entries[0].Name = "." },
		"order": func(value *wireCatalogPage) {
			second := value.Entries[0]
			second.Node = idValue[FileID](114).Bytes()
			value.Entries = []wireCatalogEntry{second, value.Entries[0]}
		},
	}
	for name, mutate := range pageMutations {
		t.Run("page-"+name, func(t *testing.T) {
			value := stored
			value.Entries = append([]wireCatalogEntry(nil), stored.Entries...)
			mutate(&value)
			encoded, err := pageWireEnc.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeCatalogPage(encoded); !errors.Is(err, ErrInvalidPagePayload) {
				t.Fatalf("hostile page accepted: %v", err)
			}
		})
	}
	if _, err := DecodeCatalogPage(nil); !errors.Is(err, ErrInvalidPagePayload) {
		t.Fatalf("empty page accepted: %v", err)
	}
	if _, err := DecodeCatalogPage(make([]byte, MaxCatalogPayloadBytes+1)); !errors.Is(err, ErrInvalidPagePayload) {
		t.Fatalf("oversized page accepted: %v", err)
	}
	mismatched := validPage
	mismatched.address.PageIndex++
	if _, err := mismatched.decode(); !errors.Is(err, ErrInvalidPagePayload) {
		t.Fatalf("address-mismatched payload accepted: %v", err)
	}
}

func TestDirectorySequenceRejectsCrossPageIdentityOrderAndLimitViolations(t *testing.T) {
	share := idValue[ShareInstance](1)
	directory := idValue[DirectoryID](120)
	generation := idValue[DirectoryGeneration](121)
	entryA, _ := NewFileEntry(idValue[FileID](122), "alpha", 1, ModifiedTime{})
	entryZ, _ := NewFileEntry(idValue[FileID](123), "zeta", 1, ModifiedTime{})
	page := func(t *testing.T, spec CatalogPageSpec) CatalogPage {
		t.Helper()
		value, _, err := NewCatalogPage(spec)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := page(t, CatalogPageSpec{
		ShareInstance: share, DirectoryID: directory, Generation: generation, PageCount: 2, Entries: []Entry{entryZ},
	})
	terminal := page(t, CatalogPageSpec{
		ShareInstance: share, DirectoryID: directory, Generation: generation, PageIndex: 1, PageCount: 2,
		Previous: first.Commitment(), Entries: []Entry{entryA},
	})
	var chain DirectoryPageChainValidator
	if err := chain.AcceptPage(CatalogPage{}); !errors.Is(err, ErrPageSequence) {
		t.Fatalf("commitment-free page = %v", err)
	}
	if err := chain.AcceptPage(first); err != nil {
		t.Fatal(err)
	}
	if err := chain.AcceptPage(terminal); !errors.Is(err, ErrPageSequence) {
		t.Fatalf("cross-page order = %v", err)
	}
	if chain.NextPageIndex() != 1 || chain.EntryCount() != 1 || chain.Terminal() {
		t.Fatalf("failed AcceptPage mutated chain state: next=%d entries=%d terminal=%v", chain.NextPageIndex(), chain.EntryCount(), chain.Terminal())
	}

	identityChange := page(t, CatalogPageSpec{
		ShareInstance: idValue[ShareInstance](2), DirectoryID: directory, Generation: generation, PageIndex: 1, PageCount: 2,
		Previous: first.Commitment(), Entries: []Entry{entryZ},
	})
	chain = DirectoryPageChainValidator{}
	_ = chain.AcceptPage(first)
	if err := chain.AcceptPage(identityChange); !errors.Is(err, ErrPageSequence) {
		t.Fatalf("generation identity change = %v", err)
	}

	pageCountChange := page(t, CatalogPageSpec{
		ShareInstance: share, DirectoryID: directory, Generation: generation, PageIndex: 1, PageCount: 3,
		Previous: first.Commitment(), Entries: []Entry{entryZ},
	})
	chain = DirectoryPageChainValidator{}
	_ = chain.AcceptPage(first)
	if err := chain.AcceptPage(pageCountChange); !errors.Is(err, ErrPageSequence) {
		t.Fatalf("page count change = %v", err)
	}

	omittedCountChange := page(t, CatalogPageSpec{
		ShareInstance: share, DirectoryID: directory, Generation: generation, PageIndex: 1, PageCount: 2,
		Previous: first.Commitment(), Entries: []Entry{entryZ}, OmittedCount: 1,
	})
	chain = DirectoryPageChainValidator{}
	_ = chain.AcceptPage(first)
	if err := chain.AcceptPage(omittedCountChange); !errors.Is(err, ErrPageSequence) {
		t.Fatalf("omitted count change = %v", err)
	}

	gap := terminal
	gap.pageIndex = 2
	chain = DirectoryPageChainValidator{}
	_ = chain.AcceptPage(first)
	if err := chain.AcceptPage(gap); !errors.Is(err, ErrPageSequence) {
		t.Fatalf("page gap = %v", err)
	}

	chain = DirectoryPageChainValidator{identitySet: true, committed: CommittedDirectory{
		shareInstance: share, directoryID: directory, generation: generation, pageCount: 2, entryCount: MaxDirectoryEntries,
	}}
	if err := chain.AcceptPage(first); !errors.Is(err, ErrPageLimit) {
		t.Fatalf("entry limit = %v", err)
	}
	chain = DirectoryPageChainValidator{}
	overOmitted := first
	overOmitted.pageCount = 1
	overOmitted.omittedCount = MaxDirectoryEntries
	if err := chain.AcceptPage(overOmitted); !errors.Is(err, ErrPageLimit) {
		t.Fatalf("omitted limit = %v", err)
	}
	if chain.NextPageIndex() != 0 || chain.EntryCount() != 0 || !chain.Generation().IsZero() || chain.OmittedCount() != 0 {
		t.Fatalf("rejected page 0 mutated chain state: next=%d entries=%d omitted=%d", chain.NextPageIndex(), chain.EntryCount(), chain.OmittedCount())
	}

	chain = DirectoryPageChainValidator{}
	validTerminal := first
	validTerminal.pageCount = 1
	if err := chain.AcceptPage(validTerminal); err != nil {
		t.Fatal(err)
	}
	if err := chain.AcceptPage(validTerminal); !errors.Is(err, ErrPageSequence) {
		t.Fatalf("page after terminal = %v", err)
	}

	if _, err := NewDirectorySnapshot([]CatalogPage{validTerminal, validTerminal}); !errors.Is(err, ErrPageSequence) {
		t.Fatalf("early terminal snapshot = %v", err)
	}
	upper, _ := NewFileEntry(idValue[FileID](124), "Alpha", 1, ModifiedTime{})
	lower, _ := NewFileEntry(idValue[FileID](125), "alpha", 1, ModifiedTime{})
	nameFirst := page(t, CatalogPageSpec{
		ShareInstance: share, DirectoryID: directory, Generation: generation, PageCount: 2, Entries: []Entry{upper},
	})
	nameSecond := page(t, CatalogPageSpec{
		ShareInstance: share, DirectoryID: directory, Generation: generation, PageIndex: 1, PageCount: 2,
		Previous: nameFirst.Commitment(), Entries: []Entry{lower},
	})
	if _, err := NewDirectorySnapshot([]CatalogPage{nameFirst, nameSecond}); !errors.Is(err, ErrSiblingCollision) {
		t.Fatalf("cross-page duplicate name = %v", err)
	}
	sharedID := idValue[FileID](126)
	sharedAlpha, _ := NewFileEntry(sharedID, "alpha", 1, ModifiedTime{})
	sharedBeta, _ := NewFileEntry(sharedID, "beta", 1, ModifiedTime{})
	nodeFirst := page(t, CatalogPageSpec{
		ShareInstance: share, DirectoryID: directory, Generation: generation, PageCount: 2, Entries: []Entry{sharedAlpha},
	})
	nodeSecond := page(t, CatalogPageSpec{
		ShareInstance: share, DirectoryID: directory, Generation: generation, PageIndex: 1, PageCount: 2,
		Previous: nodeFirst.Commitment(), Entries: []Entry{sharedBeta},
	})
	if _, err := NewDirectorySnapshot([]CatalogPage{nodeFirst, nodeSecond}); !errors.Is(err, ErrSiblingCollision) {
		t.Fatalf("cross-page duplicate node = %v", err)
	}

	snapshot, err := NewDirectorySnapshot([]CatalogPage{validTerminal})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ShareInstance() != share || snapshot.DirectoryID() != directory || snapshot.Generation() != generation {
		t.Fatal("snapshot identity accessors changed committed identity")
	}
	other := snapshot
	other.pages = append([]CatalogPage(nil), snapshot.pages...)
	other.pages[0].commitment[0] ^= 0xff
	if snapshot.Equal(other) {
		t.Fatal("snapshots with different commitments compared equal")
	}
	if _, ok := snapshot.Page(math.MaxUint32); ok {
		t.Fatal("out-of-range snapshot page succeeded")
	}
	if (DirectorySnapshot{}).TerminalCommitment() != (PageCommitment{}) {
		t.Fatal("empty snapshot returned a terminal commitment")
	}
}
