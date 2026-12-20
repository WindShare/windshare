package relaysetup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayprofile"
)

const revocationStage = "revoking"

// A lost installation acknowledgement can leave a live credential even
// after the approval expires. Keep only the authority to revoke that grant.
type revocation struct {
	claimAuthority
	EnrollmentID string `json:"enrollment_id"`
	KeyDigest    string `json:"key_digest,omitempty"`
}

// The claimant can outlive the configuration that retired it. A later import
// may adopt the same key, but a receipt must never contain an installable key.
func credentialDigest(key string) string {
	if key == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(key))
	return encode(digest[:])
}

func (work revocation) matchesKey(key string) bool {
	return key != "" && work.KeyDigest == credentialDigest(key)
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
	return work.EnrollmentID != "" && work.validAuthority() &&
		(relayprofile.Candidate{PublicURL: work.RelayURL}).Validate() == nil
}

func (snapshot *Snapshot) trackRevocation(work revocation) {
	if snapshot.revocations == nil {
		snapshot.revocations = make(map[string]revocation)
	}
	snapshot.revocations[work.OperationID] = work
}

func (snapshot Snapshot) revocationFor(address string) (revocation, bool) {
	for _, work := range snapshot.revocations {
		if sameRelay(address, work.RelayURL) {
			return work, true
		}
	}
	return revocation{}, false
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
		if original.isolatedOperation(id) {
			return ErrDamagedSetup
		}
		if id != work.OperationID || !work.valid() {
			return errors.New("invalid credential revocation record")
		}
		data, err := json.Marshal(work)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(checkpointDocument{Stage: revocationStage, Data: data})
		if err != nil {
			return err
		}
		if len(encoded) > maximumCheckpointBytes {
			return errors.New("revocation record too large")
		}
		if err := tx.Put(recordName(id), encoded); err != nil {
			return err
		}
	}
	return nil
}

func (run *workflow) notifyCancellation(ctx context.Context, work revocation) error {
	var response map[string]any
	err := run.post(ctx, work.claimAuthority, "/cancel",
		map[string]string{"enrollment_id": work.EnrollmentID, "claim_secret": work.ClaimSecret}, &response)
	if err != nil {
		logFailure(run.dependencies.Log, "relay_cancel_failed", err,
			"operation_id", work.OperationID, "enrollment_id", work.EnrollmentID,
			"relay_url", work.RelayURL, "reason", err)
		return err
	}
	return nil
}

func (work revocation) failure(err error) *SetupError {
	// Completion may race a different active setup. Only this receipt can
	// identify the retry, even if the final storage transaction failed.
	return &SetupError{
		Recovery: Recovery{Action: RecoveryRevoke, PairingReceipt: PairingReceipt{OperationID: work.OperationID}, RelayURL: work.RelayURL},
		cause:    fmt.Errorf("%w: %w", ErrRevocationPending, err),
	}
}

func (run *workflow) revoke(ctx context.Context, saved Snapshot, work revocation) error {
	if work.inUse(saved) {
		run.dependencies.Log.Info("relay_revocation_skipped", "operation_id", work.OperationID, "reason", "credential_in_use")
	} else if err := run.notifyCancellation(ctx, work); err != nil {
		return work.failure(err)
	}
	_, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		// A concurrent retry may already have settled this receipt and a new
		// setup for the same address may now own the active checkpoint.
		if current.revocations[work.OperationID] == work {
			delete(current.revocations, work.OperationID)
		}
		return nil
	})
	if err != nil {
		return work.failure(err)
	}
	run.emit(nil, Progress{Stage: "cancelled", OperationID: work.OperationID, EnrollmentID: work.EnrollmentID})
	return nil
}
