package output

import (
	"bytes"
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
	mu             sync.Mutex
	opDir          *containerfs.Dir
	file           journalFile
	offset         int64
	failedAppend   *failedJournalAppend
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
	rec, err := metaToRecord(meta, true)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := j.appendLocked(rec, true); err != nil {
		_ = f.Close()
		return nil, err
	}
	return j, nil
}

func openTaskJournal(opDir *containerfs.Dir, expectedOpID receivecontract.OperationID, now func() time.Time) (*taskJournal, error) {
	if now == nil {
		now = time.Now
	}
	state, validBytes, err := readJournalState(opDir)
	if err != nil {
		return nil, err
	}
	// Verify directory-to-operation ownership before opening O_RDWR, truncating
	// a torn tail, or compacting so a mismatched directory is rejected read-only.
	if state.meta.Intent.OperationID() != expectedOpID {
		return nil, errJournalOperationMismatch
	}
	f, err := containerfs.OpenChildFile(opDir, journalFileName, os.O_RDWR, privateFileMode)
	if err != nil {
		return nil, err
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
	if j.shouldCompactLocked() {
		// Compaction is a space optimization; keep the open uncompacted journal
		// when a transient compaction failure leaves j.file valid, matching
		// appendLocked.
		if err := j.compactLocked(); err != nil && j.file == nil {
			return nil, err
		}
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
	if pub, ok := j.state.publishing[path]; ok && pub.PartName == partName {
		return stageReferenced, nil
	}
	if partial, ok := j.state.partials[path]; ok && partial.PartName == partName {
		return stageReferenced, nil
	}
	if j.failedAppend != nil && j.failedAppend.partName == partName {
		return j.failedAppend.stageEvidence(j.file)
	}
	return stageUnreferenced, nil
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
	if j.failedAppend != nil {
		return j.failedAppend
	}
	return nil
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
	next := j.state.meta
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

func (j *taskJournal) recordRetired(fileID catalog.FileID, path string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, hasPartial := j.state.partials[path]
	_, hasPublishing := j.state.publishing[path]
	if !hasPartial && !hasPublishing {
		return nil
	}
	return j.appendLocked(retiredRecord(fileID, path), false)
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
	if j.shouldCompactLocked() {
		// Compaction is a space optimization; the newly appended record is
		// already written (and synced when requested), so a transient
		// compaction failure must not fail the append as long as j.file stays open.
		if err := j.compactLocked(); err != nil && j.file == nil {
			return errors.Join(err, fs.ErrClosed)
		}
	}
	return nil
}

// rollbackAppendLocked truncates any partial or rejected bytes written beyond
// j.offset so a later append cannot concatenate onto a torn record and trap
// corruption in the middle of state.log. If truncation itself fails, further
// appends are refused so the torn bytes stay strictly at EOF for reopen.
func (j *taskJournal) rollbackAppendLocked(partName string, lineBytes int, cause error) error {
	if truncErr := j.file.Truncate(j.offset); truncErr != nil {
		j.failedAppend = &failedJournalAppend{
			partName: partName, terminatorOffset: j.offset + int64(lineBytes) - 1,
			cause: cause, rollback: truncErr,
		}
		return j.failedAppend
	}
	return cause
}

func (j *taskJournal) shouldCompactLocked() bool {
	// Skip compaction once cleanup is pending so a retiring operation never
	// rewrites or replaces state.log on a cleanup-failure path.
	if j.state.meta.cleanupPending() {
		return false
	}
	live := 1 + len(j.state.names) + len(j.state.partials) + len(j.state.publishing) + len(j.state.delivered)
	return j.state.lineCount >= journalCompactMinLines && j.state.lineCount > 2*live
}

func (j *taskJournal) compactLocked() error {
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
	for _, d := range j.state.delivered {
		if err := writeRec(deliveredToRecord(d)); err != nil {
			return err
		}
	}

	const tmpName = "state.log.compact"
	_ = containerfs.RemoveChild(j.opDir, tmpName, false)
	tmp, err := containerfs.OpenChildFile(j.opDir, tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = containerfs.RemoveChild(j.opDir, tmpName, false)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = containerfs.RemoveChild(j.opDir, tmpName, false)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = containerfs.RemoveChild(j.opDir, tmpName, false)
		return err
	}
	// Close old file handle before replacing so Windows permits overwrite rename.
	if err := j.file.Close(); err != nil {
		j.file = nil
		_ = containerfs.RemoveChild(j.opDir, tmpName, false)
		return err
	}
	j.file = nil
	renameErr := containerfs.ReplaceChild(j.opDir, tmpName, journalFileName)
	if renameErr != nil {
		_ = containerfs.RemoveChild(j.opDir, tmpName, false)
	} else {
		_ = j.opDir.Sync()
	}
	reopened, reopenErr := containerfs.OpenChildFileRetry(
		j.opDir, journalFileName, os.O_RDWR, privateFileMode, containerfs.OpenRetryStandard,
	)
	if reopenErr != nil {
		return errors.Join(renameErr, reopenErr)
	}
	j.file = reopened
	if renameErr != nil {
		return renameErr
	}
	j.offset = int64(buf.Len())
	j.failedAppend = nil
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

func partFileName(fileID catalog.FileID, locatorDigest transfer.MaterializationLocatorDigest) string {
	return hex.EncodeToString(fileID.Bytes()) + "-" + hex.EncodeToString(locatorDigest[:8]) + ".part"
}

// removeOperationDirectory deletes an operation's scratch directory while
// keeping state.log until every other entry is removed. Deleting the journal
// last ensures a transient lock on a .part file leaves the operation
// identifiable for CLI retry, while inspectOperationDir recognizes an empty
// leftover <opID> directory as cleanup-pending if the final rmdir fails.
func removeOperationDirectory(ctrlDir *containerfs.Dir, opDirName string) error {
	return removeOperationDirectoryWith(ctrlDir, opDirName, nil)
}

// removeOperationDirectoryWith deletes non-journal entries first, then runs
// beforeJournal (when non-nil) while state.log is still intact, and finally
// unlinks state.log and removes opDirName. Keeping beforeJournal between
// staging teardown and journal removal guarantees that a locked .part file
// preserves external ownership markers for retry while a marker-removal
// storage error still preserves state.log for retry.
func removeOperationDirectoryWith(ctrlDir *containerfs.Dir, opDirName string, beforeJournal func() error) error {
	return removeChildTreeDeferred(ctrlDir, opDirName, journalFileName, beforeJournal)
}

func isEmptyDir(dir *containerfs.Dir) (bool, error) {
	names, err := containerfs.ReadDirNames(dir)
	if err != nil {
		return false, err
	}
	return len(names) == 0, nil
}

func removeChildTree(parent *containerfs.Dir, name string) error {
	return removeChildTreeDeferred(parent, name, "", nil)
}

func removeChildTreeDeferred(parent *containerfs.Dir, name, deferChild string, beforeDeferred func() error) error {
	dir, err := containerfs.OpenChildDir(parent, name)
	if errors.Is(err, fs.ErrNotExist) {
		if beforeDeferred != nil {
			return beforeDeferred()
		}
		return nil
	}
	if err != nil {
		return err
	}
	names, err := containerfs.ReadDirNames(dir)
	if err != nil {
		return errors.Join(err, dir.Close())
	}
	var removeErr error
	deferredPresent := false
	for _, child := range names {
		if deferChild != "" && child == deferChild {
			deferredPresent = true
			continue
		}
		removeErr = errors.Join(removeErr, removeChildEntry(dir, child))
	}
	if removeErr == nil && beforeDeferred != nil {
		removeErr = errors.Join(removeErr, beforeDeferred())
	}
	if removeErr == nil && deferredPresent {
		removeErr = errors.Join(removeErr, removeChildEntry(dir, deferChild))
	}
	if closeErr := dir.Close(); closeErr != nil {
		removeErr = errors.Join(removeErr, closeErr)
	}
	if removeErr != nil {
		return removeErr
	}
	return containerfs.RemoveChild(parent, name, true)
}

func removeChildEntry(dir *containerfs.Dir, child string) error {
	kind, _, statErr := containerfs.LstatChild(dir, child)
	if statErr != nil {
		return statErr
	}
	switch kind {
	case containerfs.EntryAbsent:
		return nil
	case containerfs.EntryDirectory:
		return removeChildTree(dir, child)
	case containerfs.EntryOther:
		// On Windows a directory junction reports EntryOther but requires
		// FILE_DIRECTORY_FILE deletion; try non-directory first, then directory.
		if err := containerfs.RemoveChild(dir, child, false); err != nil {
			if errors.Is(err, ErrUnsafeNamespace) {
				return containerfs.RemoveChild(dir, child, true)
			}
			return err
		}
		return nil
	default:
		return containerfs.RemoveChild(dir, child, false)
	}
}
