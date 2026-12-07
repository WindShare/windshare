package catalog

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

const (
	MaxCatalogPageEntries  = 256
	MaxCatalogPayloadBytes = 60 << 10
	MaxDirectoryEntries    = 1_048_576
	PageCommitmentBytes    = 32
	// These charges deliberately exceed the current Go struct headers so a
	// receiver budget bounds decoded catalog state, not merely compact wire bytes.
	CatalogPageMemoryOverhead       = 192
	CatalogEntryMemoryOverhead      = 128
	CatalogNameMemoryOverhead       = 16
	DirectorySnapshotMemoryOverhead = 128
)

var (
	ErrPageLimit        = errors.New("catalog page exceeds its entry limit")
	ErrPageSequence     = errors.New("catalog page sequence is invalid")
	ErrSiblingCollision = errors.New("catalog siblings collide under portable name matching")
)

type PageCommitment [PageCommitmentBytes]byte

var (
	ErrCommittedRootUnavailable = errors.New("catalog committed-root capability is unavailable")
	ErrCommittedRootMismatch    = errors.New("catalog committed-root capability does not match the descriptor")
)

// CommittedRoot is the local capability proving that the synthetic root,
// private NodeRecords, and their retained budget were atomically published.
// It deliberately has no public constructor: startup and registration code
// cannot manufacture readiness before CatalogStore commits it.
type CommittedRoot struct {
	state *committedRootState
}

type committedRootState struct {
	store       *CatalogStore
	share       ShareInstance
	directory   DirectoryID
	generation  DirectoryGeneration
	reservation *BudgetReservation
}

func (root CommittedRoot) IsZero() bool { return root.state == nil }

func (root CommittedRoot) binding() (ShareInstance, DirectoryID, DirectoryGeneration, error) {
	if root.state == nil || root.state.store == nil {
		return ShareInstance{}, DirectoryID{}, DirectoryGeneration{}, ErrCommittedRootUnavailable
	}
	state := root.state
	state.store.mu.Lock()
	live := !state.store.closed && state.store.committedRoot == state && state.reservation.active()
	state.store.mu.Unlock()
	if !live {
		return ShareInstance{}, DirectoryID{}, DirectoryGeneration{}, ErrCommittedRootUnavailable
	}
	return state.share, state.directory, state.generation, nil
}

// AuthorizeRegistration must be called by the v2 registration boundary
// immediately before it emits REGISTER. ShareDescriptor is transport-neutral,
// so the local commit capability remains separate and cannot be serialized or
// replayed as if it were sender-authenticated wire data.
func (root CommittedRoot) AuthorizeRegistration(descriptor ShareDescriptor) error {
	share, directory, _, err := root.binding()
	if err != nil {
		return err
	}
	if descriptor.ShareInstance() != share || descriptor.SyntheticRoot() != directory {
		return ErrCommittedRootMismatch
	}
	return nil
}

type SyntheticRootCommitSpec struct {
	ShareInstance ShareInstance
	SyntheticRoot DirectoryID
	Generation    DirectoryGeneration
	SelectedRoots []NodeRecord
}

// NewSyntheticRootCommit builds the only catalog generation required before
// registration. It consumes already-opened selected-root records and therefore
// cannot accidentally turn share readiness into descendant traversal.
func NewSyntheticRootCommit(spec SyntheticRootCommitSpec) (DirectoryCommit, error) {
	if spec.ShareInstance.IsZero() || spec.SyntheticRoot.IsZero() || spec.Generation.IsZero() {
		return DirectoryCommit{}, errors.New("synthetic root commit requires share, root, and generation identities")
	}
	if len(spec.SelectedRoots) == 0 || len(spec.SelectedRoots) > MaxSelectedRoots {
		return DirectoryCommit{}, fmt.Errorf("synthetic root has %d selected roots; required range is 1..%d", len(spec.SelectedRoots), MaxSelectedRoots)
	}
	selected := slices.Clone(spec.SelectedRoots)
	var nameBytes uint64
	for _, record := range selected {
		if !record.valid() || record.IsSyntheticRoot() || record.Parent() != spec.SyntheticRoot {
			return DirectoryCommit{}, errors.New("synthetic root commit contains an invalid selected-root record")
		}
		nameBytes += uint64(len(record.Entry().Name()))
		if nameBytes > MaxSelectedRootNamesBytes {
			return DirectoryCommit{}, fmt.Errorf("synthetic root names exceed %d UTF-8 bytes", MaxSelectedRootNamesBytes)
		}
	}
	sort.Slice(selected, func(left, right int) bool {
		return selected[left].Entry().Name() < selected[right].Entry().Name()
	})
	entries := make([]Entry, len(selected))
	for index, record := range selected {
		entries[index] = record.Entry()
	}
	if err := validateEntryOrder(entries); err != nil {
		return DirectoryCommit{}, err
	}
	root, err := NewSyntheticRootNodeRecord(spec.SyntheticRoot)
	if err != nil {
		return DirectoryCommit{}, err
	}
	return DirectoryCommit{
		directory: root, generation: spec.Generation, children: selected, synthetic: true,
	}, nil
}

func NewPageCommitment(raw []byte) (PageCommitment, error) {
	if len(raw) != PageCommitmentBytes {
		return PageCommitment{}, fmt.Errorf("catalog page commitment must be %d bytes", PageCommitmentBytes)
	}
	var commitment PageCommitment
	copy(commitment[:], raw)
	return commitment, nil
}

func (c PageCommitment) Bytes() []byte { return append([]byte(nil), c[:]...) }
func (c PageCommitment) IsZero() bool {
	var zero PageCommitment
	return subtle.ConstantTimeCompare(c[:], zero[:]) == 1
}

type CatalogPageSpec struct {
	ShareInstance ShareInstance
	DirectoryID   DirectoryID
	Generation    DirectoryGeneration
	PageIndex     uint32
	PageCount     uint32
	Previous      PageCommitment
	Entries       []Entry
	OmittedCount  uint64
}

type CatalogPage struct {
	shareInstance ShareInstance
	directoryID   DirectoryID
	generation    DirectoryGeneration
	pageIndex     uint32
	pageCount     uint32
	previous      PageCommitment
	entries       []Entry
	omittedCount  uint64
	commitment    PageCommitment
}

func NewCatalogPage(spec CatalogPageSpec) (CatalogPage, PagePayload, error) {
	page, err := prepareCatalogPage(spec)
	if err != nil {
		return CatalogPage{}, PagePayload{}, err
	}
	payload, err := encodePagePayload(page)
	if err != nil {
		return CatalogPage{}, PagePayload{}, err
	}
	page.commitment = payload.Commitment()
	return page, payload, nil
}

func prepareCatalogPage(spec CatalogPageSpec) (CatalogPage, error) {
	if spec.ShareInstance.IsZero() || spec.DirectoryID.IsZero() || spec.Generation.IsZero() {
		return CatalogPage{}, errors.New("catalog page requires share, directory, and generation identities")
	}
	if spec.PageCount > MaxDirectoryEntries {
		return CatalogPage{}, fmt.Errorf("%w: page count %d exceeds directory limit", ErrPageLimit, spec.PageCount)
	}
	if spec.PageCount == 0 || spec.PageIndex >= spec.PageCount {
		return CatalogPage{}, fmt.Errorf("%w: page index %d is outside page count %d", ErrPageSequence, spec.PageIndex, spec.PageCount)
	}
	if len(spec.Entries) > MaxCatalogPageEntries {
		return CatalogPage{}, fmt.Errorf("%w: got %d entries", ErrPageLimit, len(spec.Entries))
	}
	if spec.OmittedCount > MaxDirectoryEntries-uint64(len(spec.Entries)) {
		return CatalogPage{}, fmt.Errorf("%w: page entries plus omitted children exceed %d", ErrPageLimit, MaxDirectoryEntries)
	}
	if len(spec.Entries) == 0 && (spec.PageCount != 1 || spec.PageIndex != 0) {
		return CatalogPage{}, fmt.Errorf("%w: only an empty directory may have an empty page", ErrPageSequence)
	}
	if (spec.PageIndex == 0) != spec.Previous.IsZero() {
		return CatalogPage{}, fmt.Errorf("%w: predecessor does not match the page index", ErrPageSequence)
	}
	entries := slices.Clone(spec.Entries)
	if err := validateEntryOrder(entries); err != nil {
		return CatalogPage{}, err
	}
	return CatalogPage{
		shareInstance: spec.ShareInstance, directoryID: spec.DirectoryID, generation: spec.Generation,
		pageIndex: spec.PageIndex, pageCount: spec.PageCount, previous: spec.Previous, entries: entries,
		omittedCount: spec.OmittedCount,
	}, nil
}

func (p CatalogPage) Address() PageAddress {
	return PageAddress{
		ShareInstance: p.shareInstance, DirectoryID: p.directoryID,
		Generation: p.generation, PageIndex: p.pageIndex,
	}
}

func validateEntryOrder(entries []Entry) error {
	seenNames := make(map[string]struct{}, len(entries))
	seenNodes := make(map[NodeID]struct{}, len(entries))
	for index, entry := range entries {
		if !entry.valid() {
			return fmt.Errorf("%w: entry %d is invalid", ErrPageSequence, index)
		}
		collisionKey := siblingCollisionKey(entry.name)
		if _, exists := seenNames[collisionKey]; exists {
			return fmt.Errorf("%w: %q", ErrSiblingCollision, entry.name)
		}
		seenNames[collisionKey] = struct{}{}
		if _, exists := seenNodes[entry.nodeID]; exists {
			return fmt.Errorf("%w: duplicate node identity", ErrSiblingCollision)
		}
		seenNodes[entry.nodeID] = struct{}{}
		if index > 0 && strings.Compare(entries[index-1].name, entry.name) >= 0 {
			return fmt.Errorf("%w: entries are not in canonical byte order", ErrPageSequence)
		}
	}
	return nil
}

func (p CatalogPage) ShareInstance() ShareInstance    { return p.shareInstance }
func (p CatalogPage) DirectoryID() DirectoryID        { return p.directoryID }
func (p CatalogPage) Generation() DirectoryGeneration { return p.generation }
func (p CatalogPage) PageIndex() uint32               { return p.pageIndex }
func (p CatalogPage) PageCount() uint32               { return p.pageCount }
func (p CatalogPage) Previous() PageCommitment        { return p.previous }
func (p CatalogPage) Entries() []Entry                { return slices.Clone(p.entries) }
func (p CatalogPage) EntryCount() int                 { return len(p.entries) }
func (p CatalogPage) Entry(index uint32) (Entry, bool) {
	if uint64(index) >= uint64(len(p.entries)) {
		return Entry{}, false
	}
	return p.entries[index], true
}
func (p CatalogPage) Terminal() bool             { return p.pageCount > 0 && p.pageIndex+1 == p.pageCount }
func (p CatalogPage) OmittedCount() uint64       { return p.omittedCount }
func (p CatalogPage) Commitment() PageCommitment { return p.commitment }
func (p CatalogPage) EstimatedMemoryBytes() uint64 {
	total := uint64(CatalogPageMemoryOverhead)
	for _, entry := range p.entries {
		total += uint64(CatalogEntryMemoryOverhead + CatalogNameMemoryOverhead + len(entry.name))
	}
	return total
}

type DirectorySnapshot struct {
	shareInstance        ShareInstance
	directoryID          DirectoryID
	generation           DirectoryGeneration
	pages                []CatalogPage
	entryCount           uint64
	omittedCount         uint64
	estimatedMemoryBytes uint64
}

// CommittedDirectory is the small, durable identity of one immutable
// generation. Pages remain backend-addressed so directory width never dictates
// the amount of live Go memory needed to browse or replay it.
type CommittedDirectory struct {
	shareInstance      ShareInstance
	directoryID        DirectoryID
	generation         DirectoryGeneration
	pageCount          uint32
	entryCount         uint64
	omittedCount       uint64
	terminalCommitment PageCommitment
}

func (d CommittedDirectory) ShareInstance() ShareInstance        { return d.shareInstance }
func (d CommittedDirectory) DirectoryID() DirectoryID            { return d.directoryID }
func (d CommittedDirectory) Generation() DirectoryGeneration     { return d.generation }
func (d CommittedDirectory) PageCount() uint32                   { return d.pageCount }
func (d CommittedDirectory) EntryCount() uint64                  { return d.entryCount }
func (d CommittedDirectory) OmittedCount() uint64                { return d.omittedCount }
func (d CommittedDirectory) TerminalCommitment() PageCommitment  { return d.terminalCommitment }
func (d CommittedDirectory) IsZero() bool                        { return d.directoryID.IsZero() }
func (d CommittedDirectory) Equal(other CommittedDirectory) bool { return d == other }

// DirectoryPageChainValidator incrementally authenticates a directory
// generation's cross-page protocol invariants (chain linkage, consistent
// identity/pageCount/omittedCount, strict canonical-name order, and cumulative
// entry + omitted limits) in strictly O(1) retained memory. Full-directory
// consumers that also require cross-page node and portable sibling-name
// uniqueness should use DirectoryGenerationValidator.
type DirectoryPageChainValidator struct {
	identitySet bool
	committed   CommittedDirectory
	nextPage    uint32
	previous    PageCommitment
	lastName    string
	terminal    bool
}

func (v DirectoryPageChainValidator) Generation() DirectoryGeneration { return v.committed.generation }
func (v DirectoryPageChainValidator) PageCount() uint32               { return v.committed.pageCount }
func (v DirectoryPageChainValidator) OmittedCount() uint64            { return v.committed.omittedCount }
func (v DirectoryPageChainValidator) NextPageIndex() uint32           { return v.nextPage }
func (v DirectoryPageChainValidator) EntryCount() uint64              { return v.committed.entryCount }
func (v DirectoryPageChainValidator) Terminal() bool                  { return v.terminal }

// DirectoryGenerationValidator incrementally authenticates the namespace
// invariants that span page boundaries. Its retained collision state is bounded
// by MaxDirectoryEntries, so callers do not need to materialize the generation.
type DirectoryGenerationValidator struct {
	chain     DirectoryPageChainValidator
	seenNames map[[sha256.Size]byte]struct{}
	seenNodes map[NodeID]struct{}
}

func (validator *DirectoryGenerationValidator) AcceptPage(page CatalogPage) error {
	nextChain := validator.chain
	if err := nextChain.AcceptPage(page); err != nil {
		return err
	}
	if validator.seenNames == nil {
		validator.seenNames = make(map[[sha256.Size]byte]struct{})
		validator.seenNodes = make(map[NodeID]struct{})
	}
	for _, entry := range page.entries {
		// A fixed-width digest prevents a wide directory from retaining every
		// attacker-controlled name while preserving fail-closed collision checks.
		collisionKey := sha256.Sum256([]byte(siblingCollisionKey(entry.name)))
		if _, exists := validator.seenNames[collisionKey]; exists {
			return fmt.Errorf("%w: %q", ErrSiblingCollision, entry.name)
		}
		validator.seenNames[collisionKey] = struct{}{}
		if _, exists := validator.seenNodes[entry.nodeID]; exists {
			return fmt.Errorf("%w: duplicate node identity", ErrSiblingCollision)
		}
		validator.seenNodes[entry.nodeID] = struct{}{}
	}
	validator.chain = nextChain
	return nil
}

func (validator *DirectoryGenerationValidator) Finish() (CommittedDirectory, error) {
	committed, err := validator.chain.Finish()
	validator.seenNames, validator.seenNodes = nil, nil
	return committed, err
}

func (v *DirectoryPageChainValidator) AcceptPage(page CatalogPage) error {
	if page.commitment.IsZero() {
		return fmt.Errorf("%w: page %d has no commitment", ErrPageSequence, page.pageIndex)
	}
	if v.terminal {
		return fmt.Errorf("%w: page follows the terminal page", ErrPageSequence)
	}
	var expectedPageCount uint32
	var expectedOmitted uint64
	if !v.identitySet {
		if page.pageIndex != 0 || page.pageCount == 0 || page.pageCount > MaxDirectoryEntries ||
			page.shareInstance.IsZero() || page.directoryID.IsZero() || page.generation.IsZero() {
			return fmt.Errorf("%w: generation does not start at page zero", ErrPageSequence)
		}
		expectedPageCount = page.pageCount
		expectedOmitted = page.omittedCount
	} else {
		if page.shareInstance != v.committed.shareInstance || page.directoryID != v.committed.directoryID ||
			page.generation != v.committed.generation || page.pageCount != v.committed.pageCount ||
			page.omittedCount != v.committed.omittedCount {
			return fmt.Errorf("%w: page %d changes generation identity, page count, or omitted count", ErrPageSequence, page.pageIndex)
		}
		expectedPageCount = v.committed.pageCount
		expectedOmitted = v.committed.omittedCount
	}
	if page.pageIndex != v.nextPage || page.pageIndex >= expectedPageCount || page.previous != v.previous {
		return fmt.Errorf("%w: page %d has a gap or predecessor mismatch", ErrPageSequence, page.pageIndex)
	}
	lastName := v.lastName
	for _, entry := range page.entries {
		if lastName != "" && strings.Compare(lastName, entry.name) >= 0 {
			return fmt.Errorf("%w: entries cross a page boundary out of order", ErrPageSequence)
		}
		lastName = entry.name
	}
	if uint64(len(page.entries)) > MaxDirectoryEntries-v.committed.entryCount {
		return fmt.Errorf("%w: directory has more than %d entries", ErrPageLimit, MaxDirectoryEntries)
	}
	nextEntryCount := v.committed.entryCount + uint64(len(page.entries))
	if expectedOmitted > MaxDirectoryEntries-nextEntryCount {
		return fmt.Errorf("%w: directory entries plus omitted children exceed %d", ErrPageLimit, MaxDirectoryEntries)
	}
	if !v.identitySet {
		v.identitySet = true
		v.committed.shareInstance = page.shareInstance
		v.committed.directoryID = page.directoryID
		v.committed.generation = page.generation
		v.committed.pageCount = expectedPageCount
		v.committed.omittedCount = expectedOmitted
	}
	v.lastName = lastName
	v.committed.entryCount = nextEntryCount
	if page.Terminal() {
		v.committed.terminalCommitment = page.commitment
		v.terminal = true
	}
	v.nextPage++
	v.previous = page.commitment
	return nil
}

func (v *DirectoryPageChainValidator) Finish() (CommittedDirectory, error) {
	if !v.identitySet || !v.terminal || v.nextPage != v.committed.pageCount {
		return CommittedDirectory{}, fmt.Errorf("%w: generation has no terminal page", ErrPageSequence)
	}
	return v.committed, nil
}

func NewDirectorySnapshot(pages []CatalogPage) (DirectorySnapshot, error) {
	if len(pages) == 0 {
		return DirectorySnapshot{}, fmt.Errorf("%w: snapshot has no pages", ErrPageSequence)
	}
	var validator DirectoryGenerationValidator
	estimatedMemoryBytes := uint64(DirectorySnapshotMemoryOverhead)
	for index, page := range pages {
		estimatedMemoryBytes += CatalogPageMemoryOverhead
		if page.pageCount != uint32(len(pages)) || page.Terminal() != (index == len(pages)-1) {
			return DirectorySnapshot{}, fmt.Errorf("%w: page count mismatch at page %d", ErrPageSequence, index)
		}
		if err := validator.AcceptPage(page); err != nil {
			return DirectorySnapshot{}, err
		}
		for _, entry := range page.entries {
			estimatedMemoryBytes += uint64(CatalogEntryMemoryOverhead + CatalogNameMemoryOverhead + len(entry.name))
		}
	}
	committed, err := validator.Finish()
	if err != nil {
		return DirectorySnapshot{}, err
	}
	return DirectorySnapshot{
		shareInstance: committed.shareInstance, directoryID: committed.directoryID, generation: committed.generation,
		pages: slices.Clone(pages), entryCount: committed.entryCount, omittedCount: committed.omittedCount,
		estimatedMemoryBytes: estimatedMemoryBytes,
	}, nil
}

func (s DirectorySnapshot) ShareInstance() ShareInstance    { return s.shareInstance }
func (s DirectorySnapshot) DirectoryID() DirectoryID        { return s.directoryID }
func (s DirectorySnapshot) Generation() DirectoryGeneration { return s.generation }
func (s DirectorySnapshot) Pages() []CatalogPage            { return slices.Clone(s.pages) }
func (s DirectorySnapshot) PageCount() int                  { return len(s.pages) }
func (s DirectorySnapshot) EntryCount() uint64              { return s.entryCount }
func (s DirectorySnapshot) OmittedCount() uint64            { return s.omittedCount }
func (s DirectorySnapshot) EstimatedMemoryBytes() uint64    { return s.estimatedMemoryBytes }
func (s DirectorySnapshot) Page(index uint32) (CatalogPage, bool) {
	if uint64(index) >= uint64(len(s.pages)) {
		return CatalogPage{}, false
	}
	return s.pages[index], true
}
func (s DirectorySnapshot) TerminalCommitment() PageCommitment {
	if len(s.pages) == 0 {
		return PageCommitment{}
	}
	return s.pages[len(s.pages)-1].commitment
}

func (s DirectorySnapshot) Equal(other DirectorySnapshot) bool {
	if s.shareInstance != other.shareInstance || s.directoryID != other.directoryID || s.generation != other.generation ||
		s.entryCount != other.entryCount || s.omittedCount != other.omittedCount ||
		s.estimatedMemoryBytes != other.estimatedMemoryBytes || len(s.pages) != len(other.pages) {
		return false
	}
	for index := range s.pages {
		if s.pages[index].commitment != other.pages[index].commitment {
			return false
		}
	}
	return true
}
