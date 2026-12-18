package receivecontract

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/networkendpoint"
)

// RecoveryScope binds a local task to an authenticated capability without
// storing a reusable link, key, relay credentials or directory names. It never
// participates in admission: a different route may still resume the task.
type RecoveryScope struct {
	share      string
	candidates []string
}

const recoveryDomain = "windshare/receive/recovery-scope"

func NewRecoveryScope(capability link.Link) RecoveryScope {
	id, err := link.ShareIDForSenderKeyHash(capability.PKHash)
	count := len(capability.Relays) + len(capability.NodeAliases)
	if err != nil || id != capability.ShareID || capability.Suite != link.SuiteSenderAuthenticated ||
		len(capability.ReadSecret) != link.ReadSecretBytes || count == 0 || count > link.MaximumRelayHints {
		return RecoveryScope{}
	}
	token := func(kind string, value []byte) string {
		mac := hmac.New(sha256.New, capability.ReadSecret)
		mac.Write(canonicalRecord(recoveryDomain, capability.PKHash, frame([]byte(kind)), value))
		return hex.EncodeToString(mac.Sum(nil))
	}
	scope := RecoveryScope{share: token("share", nil)}
	for _, raw := range capability.Relays {
		relay, err := networkendpoint.NormalizeRelay(raw)
		if err != nil {
			return RecoveryScope{}
		}
		scope.candidates = append(scope.candidates, token("relay", relay.Identity[:]))
	}
	// Signed directory aliases are immutable. Fingerprint the original hints
	// before resolution so a cache hit and a late lookup have the same scope.
	for _, alias := range capability.NodeAliases {
		scope.candidates = append(scope.candidates, token("alias", []byte(alias)))
	}
	slices.Sort(scope.candidates)
	scope.candidates = slices.Compact(scope.candidates)
	return scope
}

func (s RecoveryScope) IsZero() bool { return s.share == "" }

func (s RecoveryScope) SameShare(saved RecoveryScope) bool {
	return !s.IsZero() && s.share == saved.share
}

// Covers requires every original candidate, even if this retry was made
// with a shorter URL whose own candidates unanimously reported a stop.
func (s RecoveryScope) Covers(saved RecoveryScope) bool {
	if !s.SameShare(saved) {
		return false
	}
	for _, route := range saved.candidates {
		if !slices.Contains(s.candidates, route) {
			return false
		}
	}
	return true
}

func (s RecoveryScope) MarshalText() ([]byte, error) {
	if s.IsZero() {
		return nil, ErrInvalidReceiveContract
	}
	return []byte(s.share + "." + strings.Join(s.candidates, ".")), nil
}

func (s *RecoveryScope) UnmarshalText(raw []byte) error {
	tokens := strings.Split(string(raw), ".")
	if len(tokens) < 2 || len(tokens) > link.MaximumRelayHints+1 {
		return ErrInvalidReceiveContract
	}
	for _, token := range tokens {
		if len(token) != sha256.Size*2 {
			return ErrInvalidReceiveContract
		}
		if _, err := hex.DecodeString(token); err != nil {
			return ErrInvalidReceiveContract
		}
	}
	*s = RecoveryScope{share: tokens[0], candidates: tokens[1:]}
	return nil
}
