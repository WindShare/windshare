package output

import (
	"bytes"
	"encoding/hex"
	"os"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

// A claim is keyed by physical name. It has no revision or generation and
// must never contribute to a resume offer. A live writer may have extended
// the file past its samples. A closed writer cannot explain later growth.
type scratchClaim struct {
	fileID      catalog.FileID
	identity    nativeObjectID
	limit       uint64
	samples     []content.Range
	fingerprint [stageFingerprintBytes]byte
}

func (p partialEntry) claim() scratchClaim {
	limit := p.ExactSize
	if p.ClosedExtent != nil {
		limit = *p.ClosedExtent
	}
	if len(p.Ranges) == 0 {
		// An empty checkpoint has no samples to explain non-empty data.
		limit = 0
	}
	return scratchClaim{fileID: p.FileID, identity: p.StageIdentity, limit: limit, samples: p.Ranges, fingerprint: p.Fingerprint}
}

func (p publishingEntry) claim() scratchClaim {
	return scratchClaim{fileID: p.FileID, identity: p.PublicationIdentity, limit: p.ExactSize, fingerprint: p.Fingerprint}
}

func (c scratchClaim) matches(file *os.File, size uint64) (bool, error) {
	if len(c.samples) > 0 || c.fingerprint == ([stageFingerprintBytes]byte{}) {
		return validatePartialStage(file, size, c.limit, c.samples, c.fingerprint)
	}
	if size != c.limit {
		return false, nil
	}
	fp, err := samplePublicationFingerprint(file, size)
	return fp == c.fingerprint && err == nil, err
}

func (c scratchClaim) record(name string) journalRecord {
	rec := journalRecord{
		Kind: "scratch", PartName: name, FileID: hex.EncodeToString(c.fileID.Bytes()),
		StageIdentity: c.identity, ExtentLimit: c.limit, Ranges: c.samples,
	}
	if c.fingerprint != ([stageFingerprintBytes]byte{}) {
		rec.Fingerprint = hex.EncodeToString(c.fingerprint[:])
	}
	return rec
}

func (s *journalState) applyScratch(rec journalRecord) error {
	id, err := decodeID16[catalog.FileID](rec.FileID)
	if err != nil || !managedStageName(rec.PartName, id) || (rec.StageIdentity != "" && !rec.StageIdentity.Valid()) ||
		rec.CheckpointGen != 0 || rec.Revision != "" || rec.Path != "" || rec.PublicationIdentity != "" || rec.ClosedExtent != nil {
		return errJournalCorrupt
	}
	c := scratchClaim{fileID: id, identity: rec.StageIdentity, limit: rec.ExtentLimit, samples: rec.Ranges}
	if rec.Fingerprint != "" {
		c.fingerprint, err = decodeFingerprint(rec.Fingerprint)
		if err != nil {
			return err
		}
	} else if c.limit != 0 || len(c.samples) > 0 {
		return errJournalCorrupt
	}
	if _, err := content.NewRangeSet(c.samples); err != nil || maxRangeEnd(c.samples) > c.limit {
		return errJournalCorrupt
	}
	s.retainScratch(rec.PartName, c)
	return nil
}

func (s *journalState) retainScratch(name string, c scratchClaim) {
	// After progress is retired no future writer can fill a gap preceding
	// these samples. Leave the file unclaimed instead of persisting a claim
	// that could never pass both the size and sample checks.
	if !managedStageName(name, c.fileID) || maxRangeEnd(c.samples) > c.limit {
		return
	}
	if s.scratch == nil {
		s.scratch = make(map[string]scratchClaim)
	}
	s.scratch[name] = c
}

// Replay the ownership transfer as part of the same record that supersedes
// progress. A checkpoint for the same writer replaces its previous claim.
func (s *journalState) replaceStage(path, next string) {
	delete(s.scratch, next)
	if _, guarded := s.guards[path]; guarded {
		return
	}
	if p, ok := s.partials[path]; ok && p.PartName != next {
		s.retainScratch(p.PartName, p.claim())
	}
	if p, ok := s.publishing[path]; ok && p.PartName != next {
		s.retainScratch(p.PartName, p.claim())
	}
}

type cleanupClaim struct {
	scratchClaim
	guard *stageGuard
}

func (s *journalState) cleanupClaims() map[string]cleanupClaim {
	n := len(s.scratch) + len(s.partials) + len(s.publishing)
	if n == 0 {
		return nil
	}
	claims := make(map[string]cleanupClaim, n)
	for name, c := range s.scratch {
		claims[name] = cleanupClaim{scratchClaim: c}
	}
	add := func(path, name string, c scratchClaim) {
		claim := cleanupClaim{scratchClaim: c}
		if g, guarded := s.guards[path]; guarded {
			if !g.protects(c.fileID, name) {
				return
			}
			claim.guard = &g
		}
		claims[name] = claim
	}
	for path, p := range s.partials {
		add(path, p.PartName, p.claim())
	}
	for path, p := range s.publishing {
		add(path, p.PartName, p.claim())
	}
	return claims
}

// A matching spelling identifies a possible orphan for diagnostics only.
// Deletion still requires a journal claim and file verification.
func parseStageName(name string) (prefix string, ok bool) {
	stem, ok := strings.CutSuffix(name, ".part")
	if !ok {
		return "", false
	}
	prefix, suffix, ok := strings.Cut(stem, "-")
	if !ok {
		return "", false
	}
	if prefix == attemptPrefix {
		if len(suffix) != 2*attemptIDBytes {
			return "", false
		}
	} else {
		if len(suffix) != 2*locatorPrefixBytes || len(prefix) != 2*catalog.IdentityBytes {
			return "", false
		}
		if _, err := hex.DecodeString(prefix); err != nil {
			return "", false
		}
	}
	_, err := hex.DecodeString(suffix)
	return prefix, err == nil
}

func managedStageName(name string, id catalog.FileID) bool {
	prefix, ok := parseStageName(name)
	return ok && (prefix == attemptPrefix || prefix == hex.EncodeToString(id.Bytes()))
}

func (j *taskJournal) forgetScratch(name string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.state.scratch[name]; !ok {
		return nil
	}
	return j.appendLocked(journalRecord{Kind: "unlinked", PartName: name}, false)
}

func (tx *fileTransaction) recordScratchLocked(claim scratchClaim) error {
	id, err := tx.checkpointIdentityLocked()
	if err != nil {
		return err
	}
	claim.identity = id
	j := tx.session.op.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.appendLocked(claim.record(tx.stage.Name()), false)
}

// Only large transfers pay for a batched pre-checkpoint claim. A crash can
// lose this record, but it cannot turn unsynced bytes into reusable ranges.
func (tx *fileTransaction) claimInitialWriteLocked(offset uint64, data []byte) error {
	ranges := tx.accepted.Ranges()
	// The first range is still in memory. Keep its absolute coordinates
	// in the fingerprint without reading the same bytes back from disk.
	fp, err := sampleRangesAt(bytes.NewReader(data), offset, ranges)
	if err != nil {
		return err
	}
	return tx.recordScratchLocked(scratchClaim{fileID: tx.binding.FileID(),
		limit: tx.exactSize, samples: ranges, fingerprint: fp})
}

// Losing a sharing race at close must not make a successful later discard
// forget the writer. Capture only the extent established by this open handle.
func (tx *fileTransaction) claimBlockedRemovalLocked() error {
	f := tx.stage.File()
	size, err := tx.stage.CreatedSize()
	if err != nil {
		return err
	}
	fp, err := samplePublicationFingerprint(f, size)
	if err != nil {
		return err
	}
	if err = tx.stage.VerifyEntry(); err != nil {
		return err
	}
	return tx.recordScratchLocked(scratchClaim{fileID: tx.binding.FileID(), limit: size, fingerprint: fp})
}
