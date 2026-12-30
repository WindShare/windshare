package relayconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayprofile"
)

// ErrCorruptEligibility identifies malformed or oversized derived
// community-eligibility.json state so callers can distinguish recoverable
// sidecar corruption from primary settings or filesystem I/O failures.
var ErrCorruptEligibility = errors.New("corrupt community eligibility state")

func nativeOwner(role relayprofile.CredentialRole, node relayprofile.NodeIdentity) bool {
	return role == relayprofile.Owner && node.Platform == "native" && node.NodeKey != "" && node.Authority == ""
}

func (c Config) OwnedNative() []relayprofile.Candidate {
	var owned []relayprofile.Candidate
	for _, p := range c.Profiles {
		if nativeOwner(p.Role, p.Node) {
			owned = append(owned, p)
		}
	}
	return owned
}

// Pausing a mount must neither trigger owner probes nor forget an earlier
// refusal. Community eligibility depends on ownership, not dialability.
func (c Config) ownerKeys() []string {
	var keys []string
	for _, p := range c.Profiles {
		if nativeOwner(p.Role, p.Node) {
			keys = append(keys, p.Node.NodeKey)
		}
	}
	for _, p := range c.pending {
		if nativeOwner(p.profile.Role, p.profile.Node) {
			keys = append(keys, p.profile.Node.NodeKey)
		}
	}
	return keys
}

func (c Config) HasNativeOwner() bool { return len(c.ownerKeys()) > 0 }

type Eligibility struct {
	Disabled map[string]bool `json:"disabled,omitempty"`
	Paused   bool            `json:"paused,omitempty"`
	Notified bool            `json:"notified,omitempty"`
}

func ReadEligibility(tx *statefile.Transaction) (Eligibility, error) {
	data, err := tx.Read(statefile.CommunityEligibility)
	if errors.Is(err, os.ErrNotExist) {
		return Eligibility{}, nil
	}
	if err != nil {
		if errors.Is(err, statefile.ErrRecordTooLarge) {
			return Eligibility{}, fmt.Errorf("%w: %w", ErrCorruptEligibility, err)
		}
		return Eligibility{}, err
	}
	var e Eligibility
	if err := json.Unmarshal(data, &e); err != nil {
		return Eligibility{}, fmt.Errorf("%w: %w", ErrCorruptEligibility, err)
	}
	return e, nil
}

// EvaluateEligibility derives current community eligibility from previously
// recorded refusals, the active configuration, and any fresh owner observations.
// Only an explicit signed refusal is sticky across offline periods; a later
// reachable observation in any other state releases the refusal and its notice.
func EvaluateEligibility(current Eligibility, c Config, observed map[string]serviceauthority.PublicRelay) Eligibility {
	disabled := map[string]bool{}
	owned := c.ownerKeys()
	for _, k := range owned {
		if s := observed[k]; s == serviceauthority.RelayDisabled || s == serviceauthority.RelayUnknown && current.Disabled[k] {
			disabled[k] = true
		}
	}
	next := Eligibility{
		Disabled: disabled,
		Paused:   len(owned) > 0,
		Notified: current.Notified,
	}
	for _, key := range owned {
		if !disabled[key] {
			next.Paused = false
		}
	}
	if !next.Paused {
		next.Notified = false
	}
	return next
}

func ReconcileEligibility(tx *statefile.Transaction, c Config, observed map[string]serviceauthority.PublicRelay) (Eligibility, error) {
	e, err := ReadEligibility(tx)
	corrupt := errors.Is(err, ErrCorruptEligibility)
	if err != nil && !corrupt {
		return Eligibility{}, err
	}
	var previous []byte
	if !corrupt {
		previous, _ = json.Marshal(e)
	}
	e = EvaluateEligibility(e, c, observed)
	next, _ := json.Marshal(e)
	if corrupt || string(next) != string(previous) {
		err = tx.Put(statefile.CommunityEligibility, next)
	}
	return e, err
}

// ReadCommunityState reads saved settings and derives current community
// eligibility without acquiring a write lock unless commit recovery is pending.
// When only community-eligibility.json is corrupt, the decoded Config is still
// returned alongside an error matching ErrCorruptEligibility.
func (s FileStore) ReadCommunityState(ctx context.Context) (Config, Eligibility, error) {
	var c Config
	var e Eligibility
	err := s.Read(ctx, func(tx *statefile.Transaction, settings Config) error {
		c = settings
		stored, err := ReadEligibility(tx)
		if err != nil {
			return err
		}
		e = EvaluateEligibility(stored, c, nil)
		return nil
	})
	return c, e, err
}

func (s FileStore) TakeCommunityNotice(ctx context.Context) (bool, error) {
	// Avoid opening or locking config.json.lock when there is no undelivered notice.
	_, current, err := s.ReadCommunityState(ctx)
	if err != nil || !current.Paused || current.Notified {
		return false, err
	}
	var show bool
	err = s.Transact(ctx, func(tx *statefile.Transaction, c Config) error {
		e, err := ReconcileEligibility(tx, c, nil)
		if err != nil || !e.Paused || e.Notified {
			return err
		}
		e.Notified, show = true, true
		data, _ := json.Marshal(e)
		return tx.Put(statefile.CommunityEligibility, data)
	})
	return show, err
}
