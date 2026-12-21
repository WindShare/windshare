package relaysetup

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

// A lost installation acknowledgement can leave a live credential even
// after the approval expires. Keep only the authority to revoke that grant.
type revocation struct {
	claimAuthority
	EnrollmentID string `json:"enrollment_id"`
	KeyDigest    string `json:"key_digest"`
}

func (work revocation) matchesKey(key string) bool {
	return key != "" && work.KeyDigest == relayconfig.CredentialDigest(key)
}

func (work revocation) inUse(saved Snapshot) bool {
	for _, profile := range saved.Profiles {
		if sameRelay(profile.PublicURL, work.RelayURL) && work.matchesKey(profile.AccessKey) {
			return true
		}
	}
	return false
}

func (work revocation) valid() bool {
	digest, err := base64.RawURLEncoding.Strict().DecodeString(work.KeyDigest)
	return err == nil && len(digest) == sha256.Size && encode(digest) == work.KeyDigest &&
		work.EnrollmentID != "" && work.validAuthority() &&
		(relayprofile.Candidate{PublicURL: work.RelayURL}).Validate() == nil
}

func (snapshot Snapshot) revocationStatus(address string) RevocationStatus {
	for _, work := range snapshot.revocations {
		if sameRelay(work.RelayURL, address) {
			return RevocationDue
		}
	}
	return RevocationClear
}

func (snapshot *Snapshot) trackRevocation(work revocation) {
	if snapshot.revocations == nil {
		snapshot.revocations = make(map[string]revocation)
	}
	snapshot.revocations[work.OperationID] = work
}

// Replace the installation checkpoint at the same path in one atomic write.
// A crash leaves either the original installation or a non-installable receipt.
func stageRevocations(tx *statefile.Transaction, original Snapshot, after map[string]revocation) error {
	before := original.revocations
	for id := range before {
		if _, kept := after[id]; !kept {
			if err := tx.Delete(recordName(id)); err != nil {
				return err
			}
		}
	}
	for id, work := range after {
		if before[id] == work {
			continue
		}
		if id != work.OperationID || !work.valid() {
			return errors.New("invalid credential revocation record")
		}
		encoded, err := encodeRecord(checkpointDocument{Revocation: &work})
		if err != nil {
			return err
		}
		if err := tx.Put(recordName(id), encoded); err != nil {
			return err
		}
	}
	return nil
}

func (run *Service) notifyCancellation(ctx context.Context, work revocation) error {
	var response map[string]any
	err := run.post(ctx, work.claimAuthority, "/cancel",
		work.claimant(work.EnrollmentID), &response)
	if err != nil {
		logFailure(run.dependencies.Log, "relay_cancel_failed", err,
			"operation_id", work.OperationID, "enrollment_id", work.EnrollmentID,
			"relay_url", work.RelayURL, "reason", err)
		return err
	}
	return nil
}

type cancellationSender func(context.Context, revocation) error

func (run *Service) revoke(ctx context.Context, work revocation, notify cancellationSender) error {
	store := run.dependencies.Store
	err := store.WithRevocation(ctx, work.KeyDigest, func() error {
		// Discovery and earlier cleanups may have raced a full import. Check
		// the exact receipt under the settings lock after reserving this key.
		var send bool
		_, err := store.Update(ctx, func(current *Snapshot) error {
			if current.revocations[work.OperationID] != work {
				return nil
			}
			if work.inUse(*current) {
				delete(current.revocations, work.OperationID)
				run.dependencies.Log.Info("relay_revocation_skipped", "operation_id", work.OperationID, "reason", "credential_in_use")
				return nil
			}
			send = true
			return nil
		})
		if err != nil || !send {
			return err
		}
		if err := notify(ctx, work); err != nil {
			return err
		}
		_, err = store.Update(ctx, func(current *Snapshot) error {
			if current.revocations[work.OperationID] == work {
				delete(current.revocations, work.OperationID)
			}
			return nil
		})
		if err == nil {
			run.emit(nil, Progress{Stage: "cancelled", OperationID: work.OperationID, EnrollmentID: work.EnrollmentID})
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRevocationPending, err)
	}
	return nil
}

// An installed credential can still occupy the last device slot after the
// client lost its acknowledgement. Only the issuing console can release it.
type slotRelease struct {
	available <-chan bool
	join      func() RevocationStatus
}

func (run *Service) releaseSlots(ctx context.Context, saved Snapshot, request Request, console string) *slotRelease {
	var current, previous []revocation
	for _, work := range saved.revocations {
		if !sameRelay(request.URL, work.RelayURL) {
			continue
		}
		if sameRelay(console, work.ConsoleURL) {
			current = append(current, work)
		} else {
			previous = append(previous, work)
		}
	}
	if len(current)+len(previous) == 0 {
		return nil
	}

	available := make(chan bool, 1)
	batch := func(parent context.Context, notify cancellationSender) RevocationStatus {
		cleanup, cancel := context.WithTimeout(parent, cleanupTimeout)
		defer cancel()
		status := RevocationClear
		retry := func(work revocation) bool {
			if cleanup.Err() != nil || run.retryReceipt(cleanup, request, work, notify) != nil {
				status = RevocationDeferred
				return false
			}
			return true
		}
		// Give the active console first use of the shared time budget.
		// A stale destination must never delay a capacity decision.
		var notified bool
		for _, work := range current {
			if retry(work) && !notified {
				available <- true
				notified = true
			}
		}
		close(available)
		for _, work := range previous {
			retry(work)
		}
		return status
	}
	if request.StartRevocations != nil {
		request.StartRevocations(func(lifetime context.Context) RevocationStatus {
			return batch(lifetime, run.notifyCancellation)
		})
		return &slotRelease{available: available}
	}

	// A standalone command cannot leave a worker behind. Allow the local
	// reservation to finish, then interrupt any network wait on exit. Only a
	// confirmed response and receipt removal count as a successful revocation.
	foreground, cancel := context.WithCancel(ctx)
	reserved := make(chan struct{})
	done := make(chan RevocationStatus, 1)
	go func() {
		defer cancel()
		var started bool
		done <- batch(foreground, func(ctx context.Context, work revocation) error {
			if !started {
				close(reserved)
				started = true
			}
			return run.notifyCancellation(ctx, work)
		})
	}()
	join := func() RevocationStatus {
		select {
		case status := <-done:
			return status
		case <-reserved:
			cancel()
			return <-done
		}
	}
	return &slotRelease{available: available, join: join}
}

// Approval reserves no device slot. Only the console can decide whether a
// successful revocation satisfies the node or account limit. Retry at most once.
func (release *slotRelease) retryActivation(ctx context.Context, err error) bool {
	if release == nil || release.available == nil {
		return false
	}
	if !errors.Is(err, ErrCredentialCapacity) && !errors.Is(err, ErrAccountCredentialCapacity) {
		return false
	}
	select {
	case freed := <-release.available:
		release.available = nil
		return freed && ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (release *slotRelease) finish() RevocationStatus {
	if release == nil {
		return RevocationClear
	}
	if release.join == nil {
		return RevocationRunning
	}
	return release.join()
}
