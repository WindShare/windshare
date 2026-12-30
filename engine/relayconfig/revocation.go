package relayconfig

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"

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

func checkRevocations(tx *statefile.Transaction, config Config) error {
	for _, profile := range config.Profiles {
		if profile.AccessKey == "" {
			continue
		}
		err := tx.CheckLease(revocationLease(CredentialDigest(profile.AccessKey)))
		if errors.Is(err, statefile.ErrLeased) {
			return ErrCredentialRevoking
		}
		if err != nil {
			return err
		}
	}
	return nil
}
