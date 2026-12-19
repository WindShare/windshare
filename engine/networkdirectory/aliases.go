package networkdirectory

import (
	"context"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/nodedirectory"
)

// AliasLookup captures the next search and its wake signal under the same lock.
// A completed pass can already be stale by the time its caller reads this result.
type AliasLookup struct {
	Snapshot nodedirectory.Snapshot
	// Refresh is present only when this lookup can start or join a pass now.
	// A delayed caller must look up the aliases again on timeout or change.
	Refresh           func(context.Context, <-chan struct{}) error
	RetryAfter        time.Duration
	Changed           <-chan struct{}
	Failure           *UnavailableError
	NetworkGeneration uint64
}

func (directory *Directory) LookupAliases(aliases []string) AliasLookup {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	now := directory.config.Now()
	lookup := AliasLookup{NetworkGeneration: directory.networkGeneration}
	if directory.current.Usable(now, nodedirectory.DefaultGrace) {
		lookup.Snapshot = directory.current
	}
	if directory.ctx.Err() != nil || len(directory.config.Roots) == 0 || len(directory.config.Mirrors)+len(directory.config.FallbackMirrors) == 0 {
		lookup.Failure = blocked(Unprovisioned, directory.ctx.Err())
		return lookup
	}
	lookup.Changed = directory.changed
	if retry := directory.retryAtLocked(now); !retry.IsZero() {
		lookup.Failure = directory.unavailableLocked(now)
		lookup.RetryAfter = retry.Sub(now)
		return lookup
	}
	plan := directory.planAliasesLocked(aliases, now)
	lookup.RetryAfter = plan.retryAfter
	if len(plan.unresolved) > 0 && plan.retryAfter == 0 {
		// requestRefresh rechecks eligibility under the lock before spending
		// a read. Another link may have satisfied or deferred us in the meantime.
		lookup.Refresh = func(ctx context.Context, satisfied <-chan struct{}) error {
			return directory.RefreshAliases(ctx, plan.unresolved, satisfied)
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

// Backoff controls whether a search can spend another mirror read. A link
// still needs every unresolved alias if a new revision invalidates backoff.
type aliasPlan struct {
	unresolved []string
	retryAfter time.Duration
}

func (directory *Directory) planAliasesLocked(aliases []string, now time.Time) aliasPlan {
	var plan aliasPlan
	usable := directory.current.Usable(now, nodedirectory.DefaultGrace)
	for _, alias := range aliases {
		if _, ok := directory.current.Resolve(alias); usable && ok {
			continue
		}
		delay := directory.aliasDelayLocked(alias, now)
		if len(plan.unresolved) == 0 || delay < plan.retryAfter {
			plan.retryAfter = delay
		}
		plan.unresolved = append(plan.unresolved, alias)
	}
	return plan
}

func (directory *Directory) aliasDelayLocked(alias string, now time.Time) time.Duration {
	return max(0, directory.aliasRetries[alias].until.Sub(now))
}

func (directory *Directory) recordAliasRetriesLocked(targets map[string]struct{}, result aliasSearchResult, now time.Time) {
	var earliest time.Time
	count := 0
	for alias := range targets {
		if _, ok := directory.current.Resolve(alias); ok || directory.aliasDelayLocked(alias, now) > 0 {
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
