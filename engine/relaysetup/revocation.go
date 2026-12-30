package relaysetup

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/internal/relaymount"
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

// Ownership checks are conservative in both directions. A key adopted by
// either possible mount must not be revoked or offered as a replacement.
func (work revocation) couldBelongTo(address string) bool {
	targets := relaymount.Inspect(work.RelayURL)
	return sameRelay(address, targets.Current) || targets.Ambiguous() && sameRelay(address, targets.Previous)
}

func (work revocation) inUse(saved Snapshot) bool {
	for _, profile := range saved.AvailableProfiles() {
		if work.matchesKey(profile.AccessKey) && work.couldBelongTo(profile.PublicURL) {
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

func (snapshot Snapshot) revocationsFor(address string) []revocation {
	if len(snapshot.revocations) == 0 {
		return nil
	}
	key := receiptKey(address)
	var matches []revocation
	for _, work := range snapshot.revocations {
		if receiptKey(work.RelayURL) == key {
			matches = append(matches, work)
		}
	}
	return matches
}

func (snapshot Snapshot) revocationStatus(address string) RevocationStatus {
	if len(snapshot.revocationsFor(address)) > 0 {
		return RevocationDue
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
			"relay_url", networkendpoint.DisplayRelayAddress(work.RelayURL), "reason", err)
		return err
	}
	return nil
}

type cancellationSender func(context.Context, revocation) error

type revocationAttempt struct {
	done chan struct{}
	err  error
}

// Reserve before handing work to the host. An immediate re-pair can then
// observe the same slot release even if the worker hasn't started yet.
// The file lease still protects against imports and other processes.
func (run *Service) reserveRevocation(work revocation, notify cancellationSender) func(context.Context) error {
	attempt := &revocationAttempt{done: make(chan struct{})}
	if active, loaded := run.revoking.LoadOrStore(work, attempt); loaded {
		owner := active.(*revocationAttempt)
		return func(ctx context.Context) error {
			select {
			case <-owner.done:
				return owner.err
			case <-ctx.Done():
				return errors.Join(ErrRevocationPending, ctx.Err())
			}
		}
	}
	return func(ctx context.Context) error {
		attempt.err = run.revoke(ctx, work, notify)
		run.revoking.Delete(work)
		close(attempt.done)
		return attempt.err
	}
}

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
			targets := relaymount.Inspect(work.RelayURL)
			if current.PendingCredential(targets.Current, work.KeyDigest) ||
				targets.Ambiguous() && current.PendingCredential(targets.Previous, work.KeyDigest) {
				return relayconfig.ErrCredentialRevoking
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

// One setup may release slots left by earlier installations and then
// abandon its own claim. Only standalone callers must join before returning.
type pairingCleanup struct {
	start     func(RevocationWork)
	status    RevocationStatus
	available <-chan bool
	join      func() []RevocationRef
}

// An installed credential can still occupy the last device slot after the
// client lost its acknowledgement. Only the issuing console can release it.
func (run *Service) releaseSlots(ctx context.Context, saved Snapshot, request Request, pairing claimAuthority) *pairingCleanup {
	var current, previous []revocation
	for _, work := range saved.revocationsFor(pairing.RelayURL) {
		if sameRelay(pairing.ConsoleURL, work.ConsoleURL) {
			current = append(current, work)
		} else {
			previous = append(previous, work)
		}
	}
	release := &pairingCleanup{start: request.StartRevocations}
	if len(current)+len(previous) == 0 {
		return release
	}

	available := make(chan bool, 1)
	batch := func(parent context.Context, notify cancellationSender) []RevocationRef {
		cleanup, cancel := context.WithTimeout(parent, cleanupTimeout)
		defer cancel()
		var deferred []RevocationRef
		retry := func(work revocation) bool {
			if cleanup.Err() != nil || run.retryReceipt(cleanup, request, work, notify) != nil {
				deferred = append(deferred, work.reference())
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
		return deferred
	}
	if release.start != nil {
		release.start(func(lifetime context.Context) RevocationStatus {
			return revocationOutcome(batch(lifetime, run.notifyCancellation))
		})
		release.available, release.status = available, RevocationRunning
		return release
	}

	// A standalone command cannot leave a worker behind. Allow the local
	// reservation to finish, then interrupt any network wait on exit. Only a
	// confirmed response and receipt removal count as a successful revocation.
	foreground, cancel := context.WithCancel(ctx)
	reserved := make(chan struct{})
	done := make(chan []RevocationRef, 1)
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
	join := func() []RevocationRef {
		select {
		case refs := <-done:
			return refs
		case <-reserved:
			cancel()
			return <-done
		}
	}
	return &pairingCleanup{available: available, join: join}
}

// Approval reserves no device slot. Only the console can decide whether a
// successful revocation satisfies the node or account limit. Retry at most once.
func (release *pairingCleanup) retryActivation(ctx context.Context, err error) bool {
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

func revocationOutcome(deferred []RevocationRef) RevocationStatus {
	if len(deferred) != 0 {
		return RevocationDeferred
	}
	return RevocationClear
}

func (release *pairingCleanup) finish() (RevocationStatus, []RevocationRef) {
	if release.join == nil {
		return release.status, nil
	}
	deferred := release.join()
	return revocationOutcome(deferred), deferred
}
