package relayconfig

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/internal/statefile"
)

var ErrCredentialRevoking = errors.New("a relay credential is being revoked. Check the relay console before importing it")

// A revocation receipt can outlive the key. The same fingerprint lets an
// import coordinate with cleanup without storing a second usable credential.
func CredentialDigest(key string) string {
	if key == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(key))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func revocationLease(digest string) string { return "revoking-" + digest }

func (store FileStore) WithRevocation(ctx context.Context, digest string, action func() error) error {
	path, err := store.Location()
	if err != nil {
		return err
	}
	return statefile.WithLease(ctx, path, revocationLease(digest), action)
}

// Pending keys remain saved. Cleanup must not revoke one while the user
// is deciding whether to restore its original mount.
func (config Config) PendingCredential(address, digest string) bool {
	if len(config.pending) == 0 || digest == "" {
		return false
	}
	ep, err := networkendpoint.NormalizeRelay(address)
	if err != nil {
		return false
	}
	for _, p := range config.pending {
		if p.matchesProfile(ep.DialURL) && CredentialDigest(p.profile.AccessKey) == digest {
			return true
		}
	}
	return false
}

func checkRevocations(tx *statefile.Transaction, config Config) error {
	check := func(key string) error {
		if key == "" {
			return nil
		}
		err := tx.CheckLease(revocationLease(CredentialDigest(key)))
		if errors.Is(err, statefile.ErrLeased) {
			return ErrCredentialRevoking
		}
		return err
	}
	for _, profile := range config.Profiles {
		if err := check(profile.AccessKey); err != nil {
			return err
		}
	}
	for _, p := range config.pending {
		if err := check(p.profile.AccessKey); err != nil {
			return err
		}
	}
	return nil
}
