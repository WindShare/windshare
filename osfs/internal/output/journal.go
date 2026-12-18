package output

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

const (
	journalSyncBatchSize   = 64
	journalSyncInterval    = 2 * time.Second
	journalCompactMinLines = 256
)

var errJournalTailDirty = errors.New("osfs: task journal tail rollback failed")

// journalFile is the narrow file handle contract required by taskJournal.
// *os.File satisfies it directly; tests can wrap it to inject short writes or
// rollback failures without simulating a full filesystem.
type journalFile interface {
	io.ReaderAt
	io.WriterAt
	Stat() (fs.FileInfo, error)
	Truncate(size int64) error
	Sync() error
	Close() error
}

// A failed rollback seals the shared journal until reopen. Only the attempted
// stage can have a new reference missing from the in-memory state.
type failedJournalAppend struct {
	partName         string
	terminatorOffset int64
	cause, rollback  error
}

func (a *failedJournalAppend) Error() string { return errJournalTailDirty.Error() }

func (a *failedJournalAppend) Unwrap() []error {
	return []error{errJournalTailDirty, a.cause, a.rollback}
}

type stageCleanupDecision uint8

const (
	stageUncertain stageCleanupDecision = iota
	stageUnreferenced
	stageReferenced
)

func (a *failedJournalAppend) stageEvidence(file io.ReaderAt) (stageCleanupDecision, error) {
	// There is one writer and each line ends with its only newline. EOF before
	// the terminator proves replay will discard this tail. A complete line may
	// have lost its write acknowledgement and must survive until replay.
	var last [1]byte
	n, err := file.ReadAt(last[:], a.terminatorOffset)
	if n == 0 && errors.Is(err, io.EOF) {
		return stageUnreferenced, nil
	}
	if err != nil {
		return stageUncertain, err
	}
	if n != 1 || last[0] != '\n' {
		return stageUncertain, errJournalTailDirty
	}
	return stageUncertain, nil
}

// taskJournal owns append-only persistence and compaction for one operation.
type taskJournal struct {
	mu     sync.Mutex
	opDir  *containerfs.Dir
	file   journalFile
	offset int64
	// Appends are serialized by mu. Stage I/O only takes the shared side of
	// mutations so it can overlap journal sync and other files' writes.
	// Updating stopped requires both locks, in this order.
	mutations      sync.RWMutex
	stopped        error
	state          journalState
	dirty          bool
	unflushedCount int
	lastSync       time.Time
	now            func() time.Time
	appendHook     func(kind string) error
}

func createTaskJournal(opDir *containerfs.Dir, meta taskMeta, now func() time.Time) (*taskJournal, error) {
	if now == nil {
		now = time.Now
	}
	rec, err := metaToRecord(meta, true)
	if err != nil {
		return nil, err
	}
	f, err := containerfs.OpenChildFile(opDir, journalFileName, os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return nil, err
	}
	j := &taskJournal{
		opDir:    opDir,
		file:     f,
		state:    newJournalState(),
		lastSync: now(),
		now:      now,
	}
	if err := j.appendLocked(rec, true); err != nil {
		return nil, errors.Join(err, containerfs.UnlinkVerifiedFile(opDir, journalFileName, f), f.Close())
	}
	return j, nil
}

func openTaskJournal(opDir *containerfs.Dir, expectedOpID receivecontract.OperationID, now func() time.Time) (*taskJournal, error) {
	if now == nil {
		now = time.Now
	}
	// Replay and repair through one handle. Otherwise a replacement that
	// appears between opens could be truncated using another journal's offset.
	f, err := containerfs.OpenChildFile(opDir, journalFileName, os.O_RDWR, privateFileMode)
	if err != nil {
		return nil, err
	}
	state, validBytes, err := readJournalStateFromReader(f)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if state.meta.Intent.OperationID() != expectedOpID {
		return nil, errors.Join(errJournalOperationMismatch, f.Close())
	}
	if state.tornTail {
		if err := f.Truncate(validBytes); err != nil {
			_ = f.Close()
			return nil, err
		}
		state.tornTail = false
	}
	j := &taskJournal{
		opDir:    opDir,
		file:     f,
		offset:   validBytes,
		state:    state,
		lastSync: now(),
		now:      now,
	}
	if err := j.compactIfNeededLocked(); err != nil {
		return nil, err
	}
	return j, nil
}

func (j *taskJournal) meta() taskMeta {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state.meta
}

func (j *taskJournal) retirementSnapshot() (meta taskMeta, hasDelivered bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state.meta, len(j.state.delivered) > 0
}

func (j *taskJournal) nameMappings() []NameMapping {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]NameMapping, 0, len(j.state.names))
	for _, m := range j.state.names {
		out = append(out, m)
	}
	return out
}

func (j *taskJournal) nameAdjustmentSnapshot() ([]NameMapping, map[string]struct{}, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	hasDelivered := len(j.state.delivered) > 0
	if len(j.state.names) == 0 {
		return nil, nil, hasDelivered
	}
	mappings := make([]NameMapping, 0, len(j.state.names))
	for _, m := range j.state.names {
		mappings = append(mappings, m)
	}
	var delivered map[string]struct{}
	if hasDelivered {
		delivered = make(map[string]struct{}, len(j.state.delivered))
		for path := range j.state.delivered {
			delivered[path] = struct{}{}
		}
	}
	return mappings, delivered, hasDelivered
}

func (j *taskJournal) lookupDelivered(fileID catalog.FileID, path string) (deliveredEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entry, ok := j.state.delivered[path]
	if !ok || entry.FileID != fileID {
		return deliveredEntry{}, false
	}
	return entry, true
}

// A guard protects an older slot without claiming the current attempt. An
// applied checkpoint, even after a failed Sync, can still be replayed.
func (j *taskJournal) stageCleanup(path, partName string) (stageCleanupDecision, error) {
	if j == nil {
		return stageUncertain, fs.ErrClosed
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return stageUncertain, fs.ErrClosed
	}
	if guard, ok := j.state.guards[path]; ok && guard.PartName == partName {
		return stageReferenced, nil
	}
	if pub, ok := j.state.publishing[path]; ok && pub.PartName == partName {
		return stageReferenced, nil
	}
	if partial, ok := j.state.partials[path]; ok && partial.PartName == partName {
		return stageReferenced, nil
	}
	if failed, ok := errors.AsType[*failedJournalAppend](j.stopped); ok && failed.partName == partName {
		return failed.stageEvidence(j.file)
	}
	return stageUnreferenced, nil
}

func (j *taskJournal) mutateStage(attempt func() error) error {
	j.mutations.RLock()
	defer j.mutations.RUnlock()
	if j.stopped != nil {
		return j.stopped
	}
	return attempt()
}

func (j *taskJournal) writable() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.writableLocked()
}

func (j *taskJournal) writableLocked() error {
	if j.file == nil {
		return fs.ErrClosed
	}
	return j.stopped
}

func (j *taskJournal) publicationRecovery(path string) publicationRecovery {
	j.mu.Lock()
	defer j.mu.Unlock()
	var recovery publicationRecovery
	if p, ok := j.state.publishing[path]; ok {
		recovery.intent = new(p)
	}
	if g, ok := j.state.guards[path]; ok {
		recovery.guard = new(g)
	}
	return recovery
}

// A collision is a hint about the public name, never evidence of a writer
// or a checkpoint. Only collisions pay for a record, batched like receipts.
func (j *taskJournal) recordCollision(path string, id catalog.FileID) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	// An interrupted rename already records the same diagnostic, unless a
	// pending retry guard masks the publication in the recovery inventory.
	if pub, ok := j.state.publishing[path]; ok && pub.FileID == id && pub.BlockedReason == transfer.ItemBlockPublicationAmbiguous {
		if _, guarded := j.state.guards[path]; !guarded {
			return nil
		}
	}
	if j.state.collisions[path] == id {
		return nil
	}
	return j.appendLocked(collisionRecord(path, id), false)
}

// A retry paused before its next checkpoint has no newer partial or receipt
// to supersede the old collision. Never rewrite byte evidence just to clear it.
func (j *taskJournal) resolveCollision(path string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, exists := j.state.collisions[path]; !exists {
		return nil
	}
	return j.appendLocked(journalRecord{Kind: "collision_resolved", Path: path}, false)
}

func collisionRecord(path string, id catalog.FileID) journalRecord {
	return journalRecord{Kind: "collision", Path: path, FileID: hex.EncodeToString(id.Bytes())}
}

func (j *taskJournal) recordGuard(g stageGuard) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	// Delivery lookup and file admission can observe the same missing stage.
	if prev, ok := j.state.guards[g.Path]; ok && prev == g && !j.dirty {
		return j.writableLocked()
	}
	return j.appendLocked(g.record(), true)
}

func (j *taskJournal) lookupPartial(path string) (partialEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entry, ok := j.state.partials[path]
	if !ok {
		return partialEntry{}, false
	}
	entry.Ranges = slices.Clone(entry.Ranges)
	return entry, true
}

func (j *taskJournal) lookupPublishing(path string) (publishingEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entry, ok := j.state.publishing[path]
	return entry, ok
}

func (j *taskJournal) recordLifecycle(lifecycle string, attention AttentionReason) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.recordLifecycleLocked(j.state.meta, lifecycle, attention)
}

func (j *taskJournal) recordCleanup(intent retirementIntent, attention AttentionReason) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	meta := j.state.meta
	// Aggregate only when retirement fails. Normal downloads never walk
	// receipts again or append a completion record.
	if intent.final.Outcome == transfer.DirectTreeOutcomeSuccess && meta.Delivery == nil {
		delivery := &DeliverySummary{
			Files: uint64(len(j.state.delivered)), CountersExact: true,
			SourceOmittedEntries: intent.final.SourceOmittedEntries,
		}
		for _, file := range j.state.delivered {
			if file.ExactSize > ^uint64(0)-delivery.Bytes {
				delivery.CountersExact = false
			}
			delivery.Bytes = saturatingAddUint64(delivery.Bytes, file.ExactSize)
		}
		meta.Delivery = delivery
	}
	return j.recordLifecycleLocked(meta, intent.mode.pendingLifecycle(), attention)
}

func (j *taskJournal) recordLifecycleLocked(next taskMeta, lifecycle string, attention AttentionReason) error {
	next.Lifecycle = lifecycle
	next.Attention = attention
	next.StateGen++
	rec, err := metaToRecord(next, false)
	if err != nil {
		return err
	}
	return j.appendLocked(rec, true)
}

func (j *taskJournal) recordName(mapping NameMapping) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.appendLocked(nameToRecord(mapping), false)
}

func (j *taskJournal) recordPartial(entry partialEntry, syncNow bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.appendLocked(partialToRecord(entry), syncNow)
}

// Only a pause without new ranges or the first resume of a paused writer
// needs a separate transition. Batch it with the next journal flush.
func (j *taskJournal) setClosedExtent(path, name string, extent *uint64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	p, ok := j.state.partials[path]
	// Reopening and pausing without writing must not legitimize bytes
	// added externally while the writer was closed.
	if !ok || p.PartName != name || (p.ClosedExtent == nil) == (extent == nil) {
		return nil
	}
	if _, guarded := j.state.guards[path]; guarded {
		return nil
	}
	// Repeating every saved range here would amplify the cost of opening
	// a fragmented download, especially when space is already scarce.
	return j.appendLocked(journalRecord{Kind: "writer", Path: path, PartName: name, ClosedExtent: extent}, false)
}

func (j *taskJournal) recordPublishing(entry publishingEntry, syncNow bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.appendLocked(publishingToRecord(entry), syncNow)
}

func (j *taskJournal) recordDelivered(entry deliveredEntry, syncNow bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.appendLocked(deliveredToRecord(entry), syncNow)
}

func (j *taskJournal) recordRetired(fileID catalog.FileID, path, partName string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, hasPartial := j.state.partials[path]
	_, hasPublishing := j.state.publishing[path]
	_, hasClaim := j.state.scratch[partName]
	if _, guarded := j.state.guards[path]; !guarded && !hasPartial && !hasPublishing && !hasClaim {
		return nil
	}
	rec := retiredRecord(fileID, path)
	rec.PartName = partName
	return j.appendLocked(rec, false)
}

func retiredRecord(fileID catalog.FileID, path string) journalRecord {
	return journalRecord{Kind: "retired", FileID: hex.EncodeToString(fileID.Bytes()), Path: path}
}

// A recovery update changes the status of existing evidence. Retry a rejected
// append once while it still owns the journal lock. After apply, a failed Sync
// leaves the record dirty for the next flush and must never replay the append.
func (j *taskJournal) updateRecovery(rec journalRecord) (retryCause, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.writeRecordLocked(rec); err != nil {
		if journalUnavailable(err) {
			return nil, err
		}
		retryCause = err
		if err := j.writeRecordLocked(rec); err != nil {
			return retryCause, err
		}
	}
	return retryCause, j.finishAppendLocked(rec.Kind != "retired")
}

func journalUnavailable(err error) bool {
	class, _ := ClassifyNativeError(err)
	return class == NativeErrorNoSpace || class == NativeErrorInvalidHandle ||
		errors.Is(err, fs.ErrClosed) || errors.Is(err, errJournalTailDirty) || errors.Is(err, errJournalCorrupt)
}

func (j *taskJournal) flush() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil || !j.dirty {
		return nil
	}
	if err := j.file.Sync(); err != nil {
		return err
	}
	j.dirty = false
	j.unflushedCount = 0
	j.lastSync = j.now()
	return nil
}

func (j *taskJournal) stopMutationsLocked() {
	j.mutations.Lock()
	defer j.mutations.Unlock()
	if j.stopped == nil {
		j.stopped = fs.ErrClosed
	}
}

func (j *taskJournal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return nil
	}
	var err error
	if j.dirty {
		err = j.file.Sync()
		j.dirty = false
		j.unflushedCount = 0
	}
	j.stopMutationsLocked()
	err = errors.Join(err, j.file.Close())
	j.file = nil
	return err
}

func (j *taskJournal) appendLocked(rec journalRecord, syncNow bool) error {
	if err := j.writeRecordLocked(rec); err != nil {
		return err
	}
	return j.finishAppendLocked(syncNow)
}

func (j *taskJournal) writeRecordLocked(rec journalRecord) error {
	if err := j.writableLocked(); err != nil {
		return err
	}
	if j.appendHook != nil {
		if err := j.appendHook(rec.Kind); err != nil {
			return err
		}
	}
	line, err := encodeJournalLine(rec)
	if err != nil {
		return err
	}
	n, err := j.file.WriteAt(line, j.offset)
	if err == nil && n != len(line) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = j.state.apply(rec)
	}
	if err != nil {
		return j.rollbackAppendLocked(rec.PartName, len(line), err)
	}
	j.offset += int64(n)
	j.state.lineCount++
	j.dirty = true
	j.unflushedCount++
	return nil
}

func (j *taskJournal) finishAppendLocked(syncNow bool) error {
	if syncNow || j.unflushedCount >= journalSyncBatchSize || j.now().Sub(j.lastSync) >= journalSyncInterval {
		if err := j.file.Sync(); err != nil {
			return err
		}
		j.dirty = false
		j.unflushedCount = 0
		j.lastSync = j.now()
	}
	return j.compactIfNeededLocked()
}

// Both reopen and append can continue with the original journal when
// compaction fails before exchanging its handle.
func (j *taskJournal) compactIfNeededLocked() error {
	if !j.shouldCompactLocked() {
		return nil
	}
	if err := j.compactLocked(); err != nil && j.file == nil {
		return errors.Join(err, fs.ErrClosed)
	}
	return nil
}

// rollbackAppendLocked truncates any partial or rejected bytes written beyond
// j.offset so a later append cannot concatenate onto a torn record and trap
// corruption in the middle of state.log. If truncation itself fails, further
// appends are refused so the torn bytes stay strictly at EOF for reopen.
func (j *taskJournal) rollbackAppendLocked(partName string, lineBytes int, cause error) error {
	// Once rollback starts no new write or rename may pass until the
	// previous journal boundary is restored or the task is sealed.
	j.mutations.Lock()
	defer j.mutations.Unlock()
	if truncErr := j.file.Truncate(j.offset); truncErr != nil {
		j.stopped = &failedJournalAppend{
			partName: partName, terminatorOffset: j.offset + int64(lineBytes) - 1,
			cause: cause, rollback: truncErr,
		}
		return j.stopped
	}
	return cause
}

// Header-only admission must release a completed selection even while inventory
// still offers cleanup. Keep the evidence needed for retry without rewriting
// the history of a large delivered tree.
func (j *taskJournal) releaseSelectionForReview() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.state.delivered = nil
	j.state.names = nil
	j.state.collisions = nil
	if err := j.compactLocked(); err != nil {
		return err
	}
	j.state.meta.CleanupOnly = true
	return nil
}

func (j *taskJournal) shouldCompactLocked() bool {
	// Only releaseSelectionForReview may replace a pending journal. Ordinary
	// cleanup failures must preserve the header and its reservation.
	if j.state.meta.cleanupPending() {
		return false
	}
	live := 1 + len(j.state.scratch) + len(j.state.guards) + len(j.state.collisions) + len(j.state.names) +
		len(j.state.partials) + len(j.state.publishing) + len(j.state.delivered)
	return j.state.lineCount >= journalCompactMinLines && j.state.lineCount > 2*live
}

func (j *taskJournal) compactLocked() error {
	if err := j.writableLocked(); err != nil {
		return err
	}
	var buf bytes.Buffer
	lines := 0
	writeRec := func(rec journalRecord) error {
		line, err := encodeJournalLine(rec)
		if err != nil {
			return err
		}
		buf.Write(line)
		lines++
		return nil
	}
	metaRec, err := metaToRecord(j.state.meta, true)
	if err != nil {
		return err
	}
	if err := writeRec(metaRec); err != nil {
		return err
	}
	for _, m := range j.state.names {
		if err := writeRec(nameToRecord(m)); err != nil {
			return err
		}
	}
	for name, claim := range j.state.scratch {
		if err := writeRec(claim.record(name)); err != nil {
			return err
		}
	}
	for _, p := range j.state.partials {
		if err := writeRec(partialToRecord(p)); err != nil {
			return err
		}
	}
	for _, p := range j.state.publishing {
		if err := writeRec(publishingToRecord(p)); err != nil {
			return err
		}
	}
	// Guards must follow their evidence because a newer checkpoint releases a guard.
	for _, g := range j.state.guards {
		if err := writeRec(g.record()); err != nil {
			return err
		}
	}
	for _, d := range j.state.delivered {
		if err := writeRec(deliveredToRecord(d)); err != nil {
			return err
		}
	}

	// A more recent admission or delivery supersedes a collision on replay.
	for path, id := range j.state.collisions {
		if err := writeRec(collisionRecord(path, id)); err != nil {
			return err
		}
	}
	return j.installCompactedLogLocked(buf.Bytes(), lines)
}

func (j *taskJournal) installCompactedLogLocked(data []byte, lines int) error {
	// A previous compact name may belong to a different writer or a sync
	// conflict. Never unlink by spelling, including on failed compaction.
	original, err := j.file.Stat()
	if err != nil {
		return err
	}
	stage := containerfs.NewStagedFile(j.opDir, journalFileName+".compact-"+rand.Text(), nil)
	if err := stage.EnsureWriter(privateFileMode); err != nil {
		return err
	}
	abort := func(cause error) error { return errors.Join(cause, stage.AbortCreation()) }
	if err := stage.WriteAt(data, 0); err != nil {
		return abort(err)
	}
	if err := stage.File().Sync(); err != nil {
		return abort(err)
	}
	if err := stage.VerifySize(uint64(len(data))); err != nil {
		return abort(err)
	}
	if _, err := readVerifiedJournalHeader(j.opDir, j.state.meta.Intent.OperationID()); err != nil {
		// A displaced log cannot durably record new progress. Closing it also
		// tells append and reopen that this was not an optional compaction miss.
		j.stopMutationsLocked()
		closeErr := j.file.Close()
		j.file = nil
		return abort(errors.Join(errStageDisplaced, err, closeErr))
	}
	if err := j.file.Close(); err != nil {
		j.stopMutationsLocked()
		j.file = nil
		return abort(err)
	}
	j.file = nil
	if err := stage.Replace(journalFileName, original); err != nil {
		failure := abort(err)
		reopened, openErr := containerfs.OpenChildFileRetry(j.opDir, journalFileName, os.O_RDWR, privateFileMode, containerfs.OpenRetryStandard)
		if openErr != nil {
			j.stopMutationsLocked()
			return errors.Join(failure, openErr)
		}
		actual, statErr := reopened.Stat()
		if statErr != nil || !os.SameFile(original, actual) {
			j.stopMutationsLocked()
			return errors.Join(failure, statErr, errStageDisplaced, reopened.Close())
		}
		j.file = reopened
		return failure
	}
	_ = j.opDir.Sync()
	j.file = stage.File()
	j.offset = int64(len(data))
	j.state.lineCount = lines
	j.dirty = false
	j.unflushedCount = 0
	j.lastSync = j.now()
	return nil
}

func isValidOpDirName(name string) (receivecontract.OperationID, bool) {
	if len(name) != receivecontract.StableIdentityBytes*2 || strings.ToLower(name) != name {
		return receivecontract.OperationID{}, false
	}
	raw, err := hex.DecodeString(name)
	if err != nil {
		return receivecontract.OperationID{}, false
	}
	id, err := receivecontract.OperationIDFromBytes(raw)
	if err != nil {
		return receivecontract.OperationID{}, false
	}
	return id, true
}

const locatorPrefixBytes = 8

func partFileName(fileID catalog.FileID, locatorDigest transfer.MaterializationLocatorDigest) string {
	return hex.EncodeToString(fileID.Bytes()) + "-" + hex.EncodeToString(locatorDigest[:locatorPrefixBytes]) + ".part"
}

func isEmptyDir(dir *containerfs.Dir) (bool, error) {
	names, err := containerfs.ReadDirNames(dir)
	return len(names) == 0, err
}
