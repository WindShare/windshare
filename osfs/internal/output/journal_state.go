package output

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"strconv"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

const (
	journalHeaderReadBufferBytes   = 4 * 1024
	journalStateReadBufferBytes    = 32 * 1024
	journalMaxLineBytes            = 4 << 20
	stageFingerprintBytes          = sha256.Size
	journalLifecycleActive         = "active"
	journalLifecycleRetirePending  = "retire_pending"
	journalLifecycleDiscardPending = "discard_pending"
	journalLifecycleAttn           = "attention"
)

var (
	errJournalCorrupt           = errors.New("osfs: task journal is corrupt")
	errJournalOperationMismatch = errors.New("osfs: task journal operation ID does not match directory")
)

type journalRecord struct {
	Kind string `json:"k"`

	// Meta record ("meta")
	Intent          json.RawMessage    `json:"intent,omitempty"`
	SelectionDigest string             `json:"sel,omitempty"`
	Redownload      bool               `json:"redl,omitempty"`
	ResultRoot      resultRootIdentity `json:"result_root,omitzero"`
	Lifecycle       string             `json:"life,omitempty"`
	Attention       string             `json:"attn,omitempty"`
	StateGen        uint64             `json:"sgen,omitempty"`
	Delivery        *DeliverySummary   `json:"delivery,omitempty"`

	// Name mapping record ("name")
	LogicalPath       string `json:"lpath,omitempty"`
	PhysicalComponent string `json:"pcomp,omitempty"`
	Attempt           uint32 `json:"att,omitempty"`
	Directory         bool   `json:"dir,omitempty"`

	// File state records ("partial", "publishing", "guard", "delivered", "retired", "scratch", "unlinked", "writer")
	FileID              string          `json:"fid,omitempty"`
	Path                string          `json:"path,omitempty"`
	Revision            string          `json:"rev,omitempty"`
	Metadata            string          `json:"meta,omitempty"`
	ExactSize           uint64          `json:"size,omitempty"`
	PartName            string          `json:"part,omitempty"`
	Ranges              []content.Range `json:"ranges,omitempty"`
	CheckpointGen       uint64          `json:"cgen,omitempty"`
	BlockedReason       uint16          `json:"blk,omitempty"`
	Fingerprint         string          `json:"fp,omitempty"`
	PublicationIdentity nativeObjectID  `json:"pub_id,omitempty"`
	StageIdentity       nativeObjectID  `json:"stage_id,omitempty"`
	ClosedExtent        *uint64         `json:"closed_extent,omitempty"`
	ExtentLimit         uint64          `json:"extent_limit,omitempty"`
}

// taskHeader holds the immutable creation fields persisted on the first record
// of state.log (both at creation and after compaction). Mutable lifecycle
// fields (Lifecycle, Attention, StateGen) can be updated by later records and
// are excluded here so header-only readers cannot observe stale state.
type taskHeader struct {
	ResultRoot      resultRootIdentity
	Intent          transfer.ReceiveIntent
	SelectionDigest [transfer.SelectionSpecDigestBytes]byte
	Redownload      bool
	// CleanupOnly is set only by a terminal journal rewrite. A later
	// attention change cannot restore its reservation.
	CleanupOnly bool
}

// Presence records successful output finalization, including empty trees.
// Source omissions can still make the user's selection incomplete.
type DeliverySummary struct {
	Files                uint64 `json:"files"`
	Bytes                uint64 `json:"bytes"`
	SourceOmittedEntries uint64 `json:"omitted,omitempty"`
	CountersExact        bool   `json:"exact"`
}

type taskMeta struct {
	taskHeader
	Delivery  *DeliverySummary
	Lifecycle string
	Attention AttentionReason
	StateGen  uint64
}

func validJournalLifecycle(lifecycle string) bool {
	switch lifecycle {
	case journalLifecycleActive, journalLifecycleRetirePending, journalLifecycleDiscardPending, journalLifecycleAttn:
		return true
	default:
		return false
	}
}

func (meta taskMeta) cleanupPending() bool {
	return meta.Lifecycle == journalLifecycleRetirePending || meta.Lifecycle == journalLifecycleDiscardPending
}

func (meta taskMeta) cleanupAttention() AttentionReason {
	if meta.Attention == AttentionUnclaimed {
		return AttentionUnclaimed
	}
	return AttentionCleanup
}

// preservesResultRoot reports a completed or finished operation whose pending
// scratch cleanup must never prune delivered destination directories.
func (meta taskMeta) preservesResultRoot() bool {
	return meta.Lifecycle == journalLifecycleRetirePending
}

type partialEntry struct {
	ClosedExtent  *uint64
	StageIdentity nativeObjectID
	FileID        catalog.FileID
	Path          string
	Revision      content.FileRevision
	Metadata      content.SourceMetadata
	ExactSize     uint64
	PartName      string
	Ranges        []content.Range
	CheckpointGen uint64
	BlockedReason transfer.ItemBlockReason
	Fingerprint   [stageFingerprintBytes]byte
}

func (p partialEntry) validExtent(extent *uint64) bool {
	return extent == nil || (*extent <= p.ExactSize && *extent >= maxRangeEnd(p.Ranges))
}

func newPartialEntry(binding transfer.MaterializedFileBinding, path, partName string) partialEntry {
	desc := binding.Descriptor()
	return partialEntry{
		FileID: desc.FileID(), Path: path, PartName: partName,
		Revision: desc.FileRevision(), Metadata: desc.SourceMetadata(), ExactSize: desc.ExactSize(),
	}
}

// A guard restricts use of a name, independently of the byte evidence saved
// for it. A pending retry (no block reason) still protects the old slot.
type stageGuard struct {
	FileID         catalog.FileID
	Path, PartName string
	Reason         transfer.ItemBlockReason
}

func (g stageGuard) protects(id catalog.FileID, partName string) bool {
	return g.FileID == id && g.PartName == partName
}

func (g stageGuard) record() journalRecord {
	return journalRecord{Kind: "guard", FileID: hex.EncodeToString(g.FileID.Bytes()),
		Path: g.Path, PartName: g.PartName, BlockedReason: uint16(g.Reason)}
}

// publishingEntry records a completed staged file just before its no-replace
// rename so restart recovery can reconcile a lost delivery receipt without
// re-downloading or overwriting a foreign destination file.
type publishingEntry struct {
	FileID              catalog.FileID
	Path                string
	Revision            content.FileRevision
	Metadata            content.SourceMetadata
	ExactSize           uint64
	PartName            string
	CheckpointGen       uint64
	BlockedReason       transfer.ItemBlockReason
	Fingerprint         [stageFingerprintBytes]byte
	PublicationIdentity nativeObjectID
}

// A pending retry protects the old private name without invalidating proof
// of a public rename. The first replacement checkpoint supersedes both.
type publicationRecovery struct {
	intent *publishingEntry
	guard  *stageGuard
}

func (r publicationRecovery) canReconcileDelivery(id catalog.FileID) bool {
	p := r.intent
	if p == nil || p.FileID != id || (p.BlockedReason != 0 && p.BlockedReason != transfer.ItemBlockPublicationAmbiguous) {
		return false
	}
	return r.guard == nil || (r.guard.Reason == 0 && r.guard.protects(id, p.PartName))
}

type deliveredEntry struct {
	FileID    catalog.FileID
	Path      string
	Revision  content.FileRevision
	ExactSize uint64
}

type journalState struct {
	hasMeta    bool
	meta       taskMeta
	names      map[string]NameMapping
	guards     map[string]stageGuard
	scratch    map[string]scratchClaim
	partials   map[string]partialEntry
	publishing map[string]publishingEntry
	delivered  map[string]deliveredEntry
	lineCount  int
	tornTail   bool
}

func newJournalState() journalState {
	return journalState{
		names:      make(map[string]NameMapping),
		guards:     make(map[string]stageGuard),
		partials:   make(map[string]partialEntry),
		publishing: make(map[string]publishingEntry),
		delivered:  make(map[string]deliveredEntry),
	}
}

func (s *journalState) apply(rec journalRecord) error {
	switch rec.Kind {
	case "meta":
		return s.applyMeta(rec)
	case "name":
		return s.applyName(rec)
	case "guard":
		id, err := decodeID16[catalog.FileID](rec.FileID)
		reason := transfer.ItemBlockReason(rec.BlockedReason)
		if err != nil || rec.Path == "" || rec.PartName == "" || rec.Fingerprint != "" || len(rec.Ranges) != 0 ||
			rec.CheckpointGen != 0 || rec.StageIdentity != "" || rec.PublicationIdentity != "" ||
			(reason != 0 && reason != transfer.ItemBlockOwnedObjectUnknown && reason != transfer.ItemBlockPublicationAmbiguous &&
				reason != transfer.ItemBlockCheckpointInvalid) {
			return fmt.Errorf("%w: invalid stage guard", errJournalCorrupt)
		}
		delete(s.scratch, rec.PartName)
		s.guards[rec.Path] = stageGuard{FileID: id, Path: rec.Path, PartName: rec.PartName, Reason: reason}
		return nil
	case "scratch":
		return s.applyScratch(rec)
	case "writer":
		p, ok := s.partials[rec.Path]
		if !ok || rec.PartName != p.PartName || !p.validExtent(rec.ClosedExtent) {
			return errJournalCorrupt
		}
		p.ClosedExtent = rec.ClosedExtent
		s.partials[rec.Path] = p
		return nil
	case "unlinked":
		delete(s.scratch, rec.PartName)
		return nil
	case "partial":
		return s.applyPartial(rec)
	case "publishing":
		return s.applyPublishing(rec)
	case "delivered":
		return s.applyDelivered(rec)
	case "retired":
		s.replaceStage(rec.Path, rec.PartName)
		delete(s.guards, rec.Path)
		delete(s.partials, rec.Path)
		delete(s.publishing, rec.Path)
		return nil
	default:
		return fmt.Errorf("%w: unknown record kind %q", errJournalCorrupt, rec.Kind)
	}
}

// The chosen evidence is immutable. Reject mixed or absent methods rather
// than letting a damaged header silently downgrade a directory reservation.
func (id resultRootIdentity) validFor(kind receivecontract.ContainerEntryKind) bool {
	switch kind {
	case receivecontract.ContainerEntrySingleFile:
		return id == (resultRootIdentity{})
	case receivecontract.ContainerEntryResultRoot:
		switch id.Method {
		case rootByNativeID:
			return id.NativeID.Valid()
		case rootByMarker, rootByReservation:
			return id.NativeID == ""
		}
	}
	return false
}

func decodeTaskHeader(rec journalRecord) (taskHeader, error) {
	if rec.Kind != "meta" || len(rec.Intent) == 0 || rec.StateGen == 0 {
		return taskHeader{}, fmt.Errorf("%w: missing meta header", errJournalCorrupt)
	}
	var intent transfer.ReceiveIntent
	if err := json.Unmarshal(rec.Intent, &intent); err != nil {
		return taskHeader{}, fmt.Errorf("%w: decode intent: %w", errJournalCorrupt, err)
	}
	res, _ := intent.MaterializationPlan().DestinationReservation()
	if !rec.ResultRoot.validFor(res.EntryKind()) {
		return taskHeader{}, fmt.Errorf("%w: invalid result root identity", errJournalCorrupt)
	}
	return taskHeader{
		ResultRoot:      rec.ResultRoot,
		Intent:          intent,
		SelectionDigest: intent.SelectionSpec().Digest(),
		Redownload:      rec.Redownload,
		CleanupOnly:     rec.Lifecycle == journalLifecycleRetirePending && rec.Attention == string(AttentionUnclaimed),
	}, nil
}

func (s *journalState) applyMeta(rec journalRecord) error {
	if len(rec.Intent) > 0 {
		// Header-only scans and full replays must agree about ownership.
		if s.hasMeta {
			return fmt.Errorf("%w: duplicate meta intent", errJournalCorrupt)
		}
		header, err := decodeTaskHeader(rec)
		if err != nil {
			return err
		}
		s.meta.taskHeader = header
		s.hasMeta = true
	}
	if rec.Lifecycle != "" {
		if !validJournalLifecycle(rec.Lifecycle) {
			return fmt.Errorf("%w: invalid lifecycle %q", errJournalCorrupt, rec.Lifecycle)
		}
		s.meta.Lifecycle = rec.Lifecycle
	}
	if rec.Delivery != nil {
		if s.meta.Delivery != nil && *rec.Delivery != *s.meta.Delivery {
			return fmt.Errorf("%w: conflicting delivery summary", errJournalCorrupt)
		}
		s.meta.Delivery = rec.Delivery
	}
	if s.meta.Delivery != nil && !s.meta.preservesResultRoot() {
		return fmt.Errorf("%w: delivery outside tree retirement", errJournalCorrupt)
	}
	s.meta.Attention = AttentionReason(rec.Attention)
	if rec.StateGen > 0 {
		s.meta.StateGen = rec.StateGen
	}
	if !s.hasMeta || s.meta.StateGen == 0 {
		return fmt.Errorf("%w: missing meta header", errJournalCorrupt)
	}
	return nil
}

func (s *journalState) applyName(rec journalRecord) error {
	if rec.LogicalPath == "" || rec.PhysicalComponent == "" {
		return fmt.Errorf("%w: invalid name record", errJournalCorrupt)
	}
	s.names[rec.LogicalPath] = NameMapping{
		LogicalPath:       rec.LogicalPath,
		PhysicalComponent: rec.PhysicalComponent,
		Attempt:           rec.Attempt,
		Directory:         rec.Directory,
	}
	return nil
}

func (s *journalState) applyPartial(rec journalRecord) error {
	fid, rev, meta, err := decodeFileRecordIdentity(rec)
	if err != nil {
		return err
	}
	var fp [stageFingerprintBytes]byte
	if rec.Fingerprint != "" {
		fp, err = decodeFingerprint(rec.Fingerprint)
		if err != nil {
			return err
		}
	}
	if rec.Path == "" || rec.PartName == "" {
		return fmt.Errorf("%w: invalid partial record", errJournalCorrupt)
	}
	// Non-empty staged partials must carry a verified range fingerprint;
	// validatePartialStage rejects zero fingerprints on resume, so accepting
	// one here would clobber recoverable progress with an unusable record.
	if len(rec.Ranges) > 0 && fp == ([stageFingerprintBytes]byte{}) {
		return fmt.Errorf("%w: partial record missing stage fingerprint", errJournalCorrupt)
	}
	entry := partialEntry{
		ClosedExtent:  rec.ClosedExtent,
		StageIdentity: rec.StageIdentity,
		FileID:        fid,
		Path:          rec.Path,
		Revision:      rev,
		Metadata:      meta,
		ExactSize:     rec.ExactSize,
		PartName:      rec.PartName,
		Ranges:        slices.Clone(rec.Ranges),
		CheckpointGen: rec.CheckpointGen,
		BlockedReason: transfer.ItemBlockReason(rec.BlockedReason),
		Fingerprint:   fp,
	}
	if rec.PublicationIdentity != "" {
		return fmt.Errorf("%w: partial record with publication identity", errJournalCorrupt)
	}
	if !entry.validExtent(rec.ClosedExtent) {
		return fmt.Errorf("%w: invalid closed extent", errJournalCorrupt)
	}
	if rec.CheckpointGen == 0 || (rec.StageIdentity != "" && !rec.StageIdentity.Valid()) ||
		(entry.BlockedReason != 0 && entry.BlockedReason != transfer.ItemBlockRevisionConflict) {
		return fmt.Errorf("%w: invalid partial evidence", errJournalCorrupt)
	}
	s.replaceStage(rec.Path, rec.PartName)
	delete(s.guards, rec.Path)
	delete(s.publishing, rec.Path)
	s.partials[rec.Path] = entry
	return nil
}

func (s *journalState) applyPublishing(rec journalRecord) error {
	fid, rev, meta, err := decodeFileRecordIdentity(rec)
	if err != nil {
		return err
	}
	fp, err := decodeFingerprint(rec.Fingerprint)
	if err != nil {
		return err
	}
	reason := transfer.ItemBlockReason(rec.BlockedReason)
	if rec.Path == "" || rec.PartName == "" || rec.CheckpointGen == 0 || rec.StageIdentity != "" || len(rec.Ranges) != 0 ||
		(reason != 0 && reason != transfer.ItemBlockRevisionConflict && reason != transfer.ItemBlockPublicationAmbiguous) ||
		(rec.PublicationIdentity != "" && !rec.PublicationIdentity.Valid()) {
		return fmt.Errorf("%w: invalid publishing record", errJournalCorrupt)
	}
	s.replaceStage(rec.Path, rec.PartName)
	delete(s.guards, rec.Path)
	delete(s.partials, rec.Path)
	s.publishing[rec.Path] = publishingEntry{
		FileID:              fid,
		Path:                rec.Path,
		Revision:            rev,
		Metadata:            meta,
		ExactSize:           rec.ExactSize,
		PartName:            rec.PartName,
		CheckpointGen:       rec.CheckpointGen,
		BlockedReason:       reason,
		Fingerprint:         fp,
		PublicationIdentity: rec.PublicationIdentity,
	}
	return nil
}

func (s *journalState) applyDelivered(rec journalRecord) error {
	fid, err := decodeID16[catalog.FileID](rec.FileID)
	if err != nil {
		return err
	}
	rev, err := decodeID16[content.FileRevision](rec.Revision)
	if err != nil {
		return err
	}
	if rec.Path == "" {
		return fmt.Errorf("%w: invalid delivered record", errJournalCorrupt)
	}
	// A one-shot writer can publish at a logical path whose old partial
	// failed verification. The receipt only consumes its own publication.
	if p, ok := s.partials[rec.Path]; ok {
		if _, guarded := s.guards[rec.Path]; !guarded {
			s.retainScratch(p.PartName, p.claim())
		}
	}
	delete(s.guards, rec.Path)
	delete(s.partials, rec.Path)
	delete(s.publishing, rec.Path)
	s.delivered[rec.Path] = deliveredEntry{
		FileID:    fid,
		Path:      rec.Path,
		Revision:  rev,
		ExactSize: rec.ExactSize,
	}
	return nil
}

func decodeFileRecordIdentity(rec journalRecord) (catalog.FileID, content.FileRevision, content.SourceMetadata, error) {
	fid, err := decodeID16[catalog.FileID](rec.FileID)
	if err != nil {
		return catalog.FileID{}, content.FileRevision{}, content.SourceMetadata{}, err
	}
	rev, err := decodeID16[content.FileRevision](rec.Revision)
	if err != nil {
		return catalog.FileID{}, content.FileRevision{}, content.SourceMetadata{}, err
	}
	var meta content.SourceMetadata
	if rec.Metadata != "" {
		raw, err := hex.DecodeString(rec.Metadata)
		if err != nil {
			return catalog.FileID{}, content.FileRevision{}, content.SourceMetadata{}, fmt.Errorf("%w: metadata hex", errJournalCorrupt)
		}
		meta, err = content.SourceMetadataFromBytes(raw)
		if err != nil {
			return catalog.FileID{}, content.FileRevision{}, content.SourceMetadata{}, fmt.Errorf("%w: metadata bytes", errJournalCorrupt)
		}
	}
	return fid, rev, meta, nil
}

func decodeFingerprint(encoded string) ([stageFingerprintBytes]byte, error) {
	var out [stageFingerprintBytes]byte
	raw, err := hex.DecodeString(encoded)
	if err != nil || len(raw) != len(out) {
		return out, fmt.Errorf("%w: invalid stage fingerprint", errJournalCorrupt)
	}
	copy(out[:], raw)
	if out == ([stageFingerprintBytes]byte{}) {
		return out, fmt.Errorf("%w: zero stage fingerprint", errJournalCorrupt)
	}
	return out, nil
}

func decodeID16[T ~[catalog.IdentityBytes]byte](encoded string) (T, error) {
	var out T
	raw, err := hex.DecodeString(encoded)
	if err != nil || len(raw) != len(out) {
		return out, fmt.Errorf("%w: invalid 16-byte id", errJournalCorrupt)
	}
	copy(out[:], raw)
	return out, nil
}

func metaToRecord(meta taskMeta, includeIntent bool) (journalRecord, error) {
	rec := journalRecord{
		Kind:      "meta",
		Lifecycle: meta.Lifecycle,
		Attention: string(meta.Attention),
		StateGen:  meta.StateGen,
		Delivery:  meta.Delivery,
	}
	if includeIntent {
		encoded, err := json.Marshal(meta.Intent)
		if err != nil {
			return journalRecord{}, err
		}
		rec.Intent = encoded
		rec.SelectionDigest = hex.EncodeToString(meta.SelectionDigest[:])
		rec.Redownload = meta.Redownload
		rec.ResultRoot = meta.ResultRoot
	}
	return rec, nil
}

func nameToRecord(m NameMapping) journalRecord {
	return journalRecord{
		Kind:              "name",
		LogicalPath:       m.LogicalPath,
		PhysicalComponent: m.PhysicalComponent,
		Attempt:           m.Attempt,
		Directory:         m.Directory,
	}
}

func partialToRecord(entry partialEntry) journalRecord {
	var metaHex string
	if !entry.Metadata.IsZero() {
		metaHex = hex.EncodeToString(entry.Metadata.Bytes())
	}
	var fpHex string
	if entry.Fingerprint != ([stageFingerprintBytes]byte{}) {
		fpHex = hex.EncodeToString(entry.Fingerprint[:])
	}
	return journalRecord{
		Kind:          "partial",
		ClosedExtent:  entry.ClosedExtent,
		StageIdentity: entry.StageIdentity,
		FileID:        hex.EncodeToString(entry.FileID.Bytes()),
		Path:          entry.Path,
		Revision:      hex.EncodeToString(entry.Revision.Bytes()),
		Metadata:      metaHex,
		ExactSize:     entry.ExactSize,
		PartName:      entry.PartName,
		Ranges:        entry.Ranges,
		CheckpointGen: entry.CheckpointGen,
		BlockedReason: uint16(entry.BlockedReason),
		Fingerprint:   fpHex,
	}
}

func publishingToRecord(entry publishingEntry) journalRecord {
	var metaHex string
	if !entry.Metadata.IsZero() {
		metaHex = hex.EncodeToString(entry.Metadata.Bytes())
	}
	return journalRecord{
		Kind:                "publishing",
		FileID:              hex.EncodeToString(entry.FileID.Bytes()),
		Path:                entry.Path,
		Revision:            hex.EncodeToString(entry.Revision.Bytes()),
		Metadata:            metaHex,
		ExactSize:           entry.ExactSize,
		PartName:            entry.PartName,
		PublicationIdentity: entry.PublicationIdentity,
		CheckpointGen:       entry.CheckpointGen,
		BlockedReason:       uint16(entry.BlockedReason),
		Fingerprint:         hex.EncodeToString(entry.Fingerprint[:]),
	}
}

func deliveredToRecord(entry deliveredEntry) journalRecord {
	return journalRecord{
		Kind:      "delivered",
		FileID:    hex.EncodeToString(entry.FileID.Bytes()),
		Path:      entry.Path,
		Revision:  hex.EncodeToString(entry.Revision.Bytes()),
		ExactSize: entry.ExactSize,
	}
}

func encodeJournalLine(rec journalRecord) ([]byte, error) {
	payload, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	sum := crc32.ChecksumIEEE(payload)
	line := make([]byte, 0, 10+len(payload))
	line = fmt.Appendf(line, "%08x ", sum)
	line = append(line, payload...)
	line = append(line, '\n')
	return line, nil
}

func parseJournalLine(line []byte) (journalRecord, error) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) < 10 || line[8] != ' ' {
		return journalRecord{}, errJournalCorrupt
	}
	want, err := strconv.ParseUint(string(line[:8]), 16, 32)
	if err != nil {
		return journalRecord{}, errJournalCorrupt
	}
	payload := line[9:]
	if crc32.ChecksumIEEE(payload) != uint32(want) {
		return journalRecord{}, errJournalCorrupt
	}
	var rec journalRecord
	if err := json.Unmarshal(payload, &rec); err != nil {
		return journalRecord{}, fmt.Errorf("%w: %w", errJournalCorrupt, err)
	}
	return rec, nil
}

// readBoundedJournalLine reads at most one '\n'-terminated record (or trailing
// EOF fragment) from r, failing with errJournalCorrupt as soon as the line
// exceeds maxBytes so corrupt newline-less data cannot force unbounded memory
// allocation. The returned slice is only valid until the next read on r.
func readBoundedJournalLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	frag, err := r.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if len(frag) > maxBytes {
			return nil, errJournalCorrupt
		}
		return frag, err
	}

	var line []byte
	for {
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if len(frag) > maxBytes-len(line) {
			return nil, errJournalCorrupt
		}
		line = append(line, frag...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
		frag, err = r.ReadSlice('\n')
	}
}

// readJournalHeader reads only the immutable first record of state.log without
// replaying file-level progress entries. Callers that need mutable lifecycle
// state, full integrity validation, or per-file checkpoints must use
// readJournalState.
func readJournalHeader(opDir *containerfs.Dir) (taskHeader, error) {
	f, err := containerfs.OpenChildFileRetry(opDir, journalFileName, os.O_RDONLY, 0, containerfs.OpenRetryShort)
	if err != nil {
		return taskHeader{}, err
	}
	defer f.Close()
	return decodeJournalHeader(f)
}

func decodeJournalHeader(f io.Reader) (taskHeader, error) {
	// Bound total bytes read so a corrupt file without a newline or padded with
	// leading blank lines cannot force unbounded work during directory-wide scans.
	reader := bufio.NewReaderSize(io.LimitReader(f, journalMaxLineBytes+1), journalHeaderReadBufferBytes)
	for {
		raw, readErr := readBoundedJournalLine(reader, journalMaxLineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return taskHeader{}, readErr
		}
		if len(raw) == 0 && errors.Is(readErr, io.EOF) {
			return taskHeader{}, fmt.Errorf("%w: missing meta header", errJournalCorrupt)
		}
		if raw[len(raw)-1] != '\n' {
			return taskHeader{}, fmt.Errorf("%w: incomplete meta header", errJournalCorrupt)
		}
		trimmed := raw[:len(raw)-1]
		if len(trimmed) == 0 {
			continue
		}
		rec, parseErr := parseJournalLine(trimmed)
		if parseErr != nil {
			return taskHeader{}, parseErr
		}
		return decodeTaskHeader(rec)
	}
}

// readVerifiedJournalHeader reads the immutable first record of state.log and
// enforces that its OperationID matches the enclosing scratch directory name.
// Binding directory identity and journal OperationID together ensures each
// per-directory task.lock protects only its own public output reservation.
func readVerifiedJournalHeader(opDir *containerfs.Dir, expectedOpID receivecontract.OperationID) (taskHeader, error) {
	header, err := readJournalHeader(opDir)
	if err != nil {
		return taskHeader{}, err
	}
	if header.Intent.OperationID() != expectedOpID {
		return taskHeader{}, errJournalOperationMismatch
	}
	return header, nil
}

// readJournalState loads and validates state.log read-only. Every committed
// record is newline-terminated; any trailing bytes without a newline (from a
// mid-write crash, even if the JSON payload and CRC happen to be intact) are
// treated as an uncommitted torn tail to be truncated before appending.
// Corruption in earlier lines or a missing meta header returns errJournalCorrupt.
func readJournalState(opDir *containerfs.Dir) (journalState, int64, error) {
	f, err := containerfs.OpenChildFile(opDir, journalFileName, os.O_RDONLY, 0)
	if err != nil {
		return newJournalState(), 0, err
	}
	defer f.Close()
	return readJournalStateFromReader(f)
}

func readJournalStateFromReader(r io.Reader) (journalState, int64, error) {
	state := newJournalState()
	reader := bufio.NewReaderSize(r, journalStateReadBufferBytes)
	var validBytes int64
	for {
		raw, readErr := readBoundedJournalLine(reader, journalMaxLineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return state, 0, readErr
		}
		if len(raw) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if raw[len(raw)-1] != '\n' {
			// Newline is the frame terminator: without it the trailing write
			// never completed, and accepting it would cause the next append to
			// concatenate onto this line and corrupt state.log.
			state.tornTail = true
			break
		}
		trimmed := raw[:len(raw)-1]
		if len(trimmed) == 0 {
			validBytes += int64(len(raw))
			continue
		}
		rec, parseErr := parseJournalLine(trimmed)
		if parseErr != nil {
			return state, 0, parseErr
		}
		if err := state.apply(rec); err != nil {
			return state, 0, err
		}
		validBytes += int64(len(raw))
		state.lineCount++
	}
	if !state.hasMeta {
		return state, 0, errJournalCorrupt
	}
	return state, validBytes, nil
}
