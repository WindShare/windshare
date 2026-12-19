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
	lookup.Changed = directory.changed
	if directory.refreshing == nil {
		if retry := directory.retryAtLocked(now); !retry.IsZero() {
			lookup.Failure = directory.unavailableLocked(now)
			lookup.RetryAfter = retry.Sub(now)
		} else if len(directory.aliasRetries) > 0 {
			_, lookup.RetryAfter = directory.planAliasesLocked(aliases, now)
		}
	}
	return lookup
}

type aliasSearchResult uint8

const (
	aliasSearchIncomplete aliasSearchResult = iota + 1
	aliasNotFound

	// Give a newly published route a quick second chance. Persistent outages
	// should cost fewer directory reads than fast relay reconnection attempts.
	initialIncompleteRetry = time.Second
	incompleteRetryFactor  = 4
)

type aliasRetry struct {
	result aliasSearchResult
	until  time.Time
	delay  time.Duration
}

func (previous aliasRetry) next(result aliasSearchResult, now time.Time) aliasRetry {
	delay := MinimumBackoff
	if result == aliasSearchIncomplete {
		delay = initialIncompleteRetry
		// A later independent join should get the same quick retry.
		if previous.result == result && now.Before(previous.until.Add(MinimumBackoff)) {
			delay = min(incompleteRetryFactor*previous.delay, MinimumBackoff)
		}
	} else if previous.result == result {
		delay = min(2*previous.delay, MaximumTriggerBackoff)
	}
	return aliasRetry{result: result, until: now.Add(delay), delay: delay}
}

// Only due targets may extend a shared refresh. A mixed link can still use
// every resolved endpoint and wake at the first outstanding deadline.
func (directory *Directory) planAliasesLocked(aliases []string, now time.Time) (due []string, retryAfter time.Duration) {
	usable := directory.current.Usable(now, nodedirectory.DefaultGrace)
	for _, alias := range aliases {
		if _, ok := directory.current.Resolve(alias); usable && ok {
			continue
		}
		remaining := directory.aliasRetries[alias].until.Sub(now)
		if remaining <= 0 {
			due = append(due, alias)
		} else if retryAfter == 0 || remaining < retryAfter {
			retryAfter = remaining
		}
	}
	if len(due) > 0 {
		return due, 0
	}
	return nil, retryAfter
}

func (directory *Directory) recordAliasRetriesLocked(targets map[string]struct{}, result aliasSearchResult, now time.Time) {
	var earliest time.Time
	count := 0
	for alias := range targets {
		if _, ok := directory.current.Resolve(alias); ok {
			continue
		}
		retry := directory.aliasRetries[alias].next(result, now)
		directory.rememberAliasRetryLocked(alias, retry)
		count++
		if earliest.IsZero() || retry.until.Before(earliest) {
			earliest = retry.until
		}
	}
	if count == 0 || !directory.config.Diagnostics.Enabled() {
		return
	}
	event, field := "network_directory_alias_missing", "missing"
	if result == aliasSearchIncomplete {
		event, field = "network_directory_alias_incomplete", "unresolved"
	}
	directory.config.Diagnostics.Emit(diagnostics.New(event, diagnostics.Fields{
		"network":    diagnostics.Text(directory.config.Network),
		"refresh_id": diagnostics.Uint(directory.refreshID),
		"generation": diagnostics.Uint(directory.highest.Generation),
		"serial":     diagnostics.Uint(directory.highest.Serial),
		field:        diagnostics.Int(int64(count)),
		"retry_at":   diagnostics.Text(earliest.UTC().Format(time.RFC3339Nano)),
	}).At(now))
}

func (directory *Directory) rememberAliasRetryLocked(alias string, retry aliasRetry) {
	// Link hints are supplied by callers. Retain at most one directory's
	// worth of deadlines even if successive links name unrelated aliases.
	retries := directory.aliasRetries
	if _, exists := retries[alias]; !exists && len(retries) >= nodedirectory.MaximumNodes {
		var earliest string
		for key, entry := range retries {
			if earliest == "" || entry.until.Before(retries[earliest].until) {
				earliest = key
			}
		}
		delete(retries, earliest)
	}
	retries[alias] = retry
}
