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

func (snapshot Snapshot) hasRevocation(address string) bool {
	for _, work := range snapshot.revocations {
		if sameRelay(work.RelayURL, address) {
			return true
		}
	}
	return false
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

func (run *Service) revoke(ctx context.Context, work revocation) error {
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
		if err := run.notifyCancellation(ctx, work); err != nil {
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
