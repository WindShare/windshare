package networkdirectory

import (
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/nodedirectory"
)

// AliasLookup pairs a usable snapshot with its wake signal under the same
// lock. A receiver cannot miss a network change between lookup and sleep.
type AliasLookup struct {
	Snapshot   nodedirectory.Snapshot
	RetryAfter time.Duration
	Changed    <-chan struct{}
	Failure    *UnavailableError
}

func (directory *Directory) LookupAliases(aliases []string) AliasLookup {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	now := directory.config.Now()
	var lookup AliasLookup
	if directory.current.Usable(now, nodedirectory.DefaultGrace) {
		lookup.Snapshot = directory.current
	}
	if directory.ctx.Err() != nil || len(directory.config.Roots) == 0 || len(directory.config.Mirrors)+len(directory.config.FallbackMirrors) == 0 {
		lookup.Failure = blocked(Unprovisioned, directory.ctx.Err())
		return lookup
	}
	lookup.Changed = directory.aliasChanged
	if directory.refreshing == nil {
		if retry := directory.retryAtLocked(now); !retry.IsZero() {
			lookup.Failure = directory.unavailableLocked(now)
			lookup.RetryAfter = retry.Sub(now)
		} else if directory.aliasMiss.covers(aliases, now) {
			lookup.RetryAfter = directory.aliasMiss.until.Sub(now)
		}
	}
	return lookup
}

// A successful targeted pass may exhaust the live mirrors without finding
// its targets. Bound negative caching to one pass, independent of directory
// availability, explicit maintenance and unrelated aliases.
type aliasMiss struct {
	targets map[string]struct{}
	until   time.Time
	delay   time.Duration
}

func (miss aliasMiss) covers(aliases []string, now time.Time) bool {
	if len(aliases) == 0 || !now.Before(miss.until) {
		return false
	}
	for _, alias := range aliases {
		if _, ok := miss.targets[alias]; !ok {
			return false
		}
	}
	return true
}

func (directory *Directory) recordAliasMissLocked(targets map[string]struct{}, now time.Time) {
	missing := 0
	repeated := true
	for alias := range targets {
		if _, ok := directory.current.Resolve(alias); ok {
			continue
		}
		missing++
		if _, ok := directory.aliasMiss.targets[alias]; !ok {
			repeated = false
		}
	}
	if missing == 0 {
		return
	}
	delay := MinimumBackoff
	if repeated {
		delay = min(2*directory.aliasMiss.delay, MaximumTriggerBackoff)
	}
	until := now.Add(delay)
	directory.aliasMiss = aliasMiss{targets: targets, until: until, delay: delay}
	if directory.config.Diagnostics.Enabled() {
		directory.config.Diagnostics.Emit(diagnostics.New("network_directory_alias_missing", diagnostics.Fields{
			"network":    diagnostics.Text(directory.config.Network),
			"generation": diagnostics.Uint(directory.highest.Generation),
			"serial":     diagnostics.Uint(directory.highest.Serial),
			"missing":    diagnostics.Int(int64(missing)),
			"retry_at":   diagnostics.Text(until.UTC().Format(time.RFC3339Nano)),
		}).At(now))
	}
}

func (directory *Directory) invalidateAliasesLocked() {
	directory.aliasMiss = aliasMiss{}
	close(directory.aliasChanged)
	directory.aliasChanged = make(chan struct{})
}
