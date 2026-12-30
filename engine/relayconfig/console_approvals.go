package relayconfig

import (
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"os"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/urlhost"
	"github.com/windshare/windshare/engine/internal/statefile"
)

// Consent belongs to the local settings namespace shared by CLI and desktop.
// Portable profiles describe consoles but never authorize sending this device's name.
type ConsoleApprovals struct {
	byMount map[string]string
}

func ReadConsoleApprovals(tx *statefile.Transaction) (ConsoleApprovals, error) {
	data, err := tx.Read(statefile.ConsoleApprovals)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, statefile.ErrRecordTooLarge) {
		return ConsoleApprovals{}, nil
	}
	if err != nil {
		return ConsoleApprovals{}, err
	}
	var approvals ConsoleApprovals
	// An unreadable grant cannot confer consent or prevent a fresh confirmation.
	if json.Unmarshal(data, &approvals.byMount) != nil {
		return ConsoleApprovals{}, nil
	}
	return approvals, nil
}

func (a ConsoleApprovals) Allows(relay, origin string) bool {
	endpoint, err := networkendpoint.NormalizeRelay(relay)
	return err == nil && origin != "" && a.byMount[endpoint.DialURL] == origin
}

func (a ConsoleApprovals) With(relay, origin string) ConsoleApprovals {
	endpoint, err := networkendpoint.NormalizeRelay(relay)
	if err != nil || origin == "" || a.byMount[endpoint.DialURL] == origin {
		return a
	}
	next := make(map[string]string, len(a.byMount)+1)
	maps.Copy(next, a.byMount)
	next[endpoint.DialURL] = origin
	return ConsoleApprovals{byMount: next}
}

// A console path may change within an origin. Removing a mount, switching to
// guest access or changing the origin must retire its grant in the same commit.
func (a ConsoleApprovals) Retain(config Config) ConsoleApprovals {
	if len(a.byMount) == 0 {
		return a
	}
	next := make(map[string]string, len(a.byMount))
	for _, p := range config.Profiles {
		if p.AccessKey == "" || p.ConsoleURL == "" || ambiguousRelayPath(p.PublicURL) {
			continue
		}
		endpoint, err := networkendpoint.NormalizeRelay(p.PublicURL)
		if err != nil || a.byMount[endpoint.DialURL] == "" {
			continue
		}
		u, err := url.Parse(p.ConsoleURL)
		if err != nil {
			continue
		}
		if origin, err := urlhost.Origin(u); err == nil && origin == a.byMount[endpoint.DialURL] {
			next[endpoint.DialURL] = origin
		}
	}
	return ConsoleApprovals{byMount: next}
}

func (a ConsoleApprovals) Stage(tx *statefile.Transaction, previous ConsoleApprovals) error {
	if maps.Equal(a.byMount, previous.byMount) {
		return nil
	}
	if len(a.byMount) == 0 {
		return tx.Delete(statefile.ConsoleApprovals)
	}
	data, err := json.Marshal(a.byMount)
	if err != nil {
		return err
	}
	return tx.Put(statefile.ConsoleApprovals, data)
}

// Compare both sides of a replacement before staging settings. An import can
// repair missing or invalid settings, but cannot revive their stale grants.
func pruneConsoleApprovals(tx *statefile.Transaction, next Config) error {
	previous, err := ReadConsoleApprovals(tx)
	if err != nil || len(previous.byMount) == 0 {
		return err
	}
	current, err := ReadSettings(tx)
	if err != nil {
		return ConsoleApprovals{}.Stage(tx, previous)
	}
	return previous.Retain(current).Retain(next).Stage(tx, previous)
}
