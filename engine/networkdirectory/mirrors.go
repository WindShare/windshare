package networkdirectory

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/windshare/windshare/core/nodedirectory"
)

func (directory *Directory) orderedTier(mirrors []string) ([]string, error) {
	if len(mirrors) == 0 {
		return nil, nil
	}
	order := directory.config.Order(len(mirrors))
	ordered := make([]string, 0, len(order))
	for _, index := range order {
		if index < 0 || index >= len(mirrors) {
			return nil, nodedirectory.ErrFormat
		}
		ordered = append(ordered, mirrors[index])
	}
	return ordered, nil
}

type mirrorRead struct {
	address, tier string
	noCache       bool
}

// MirrorFailures preserves each attempt separately from the directory's own
// expiry sentinel so callers can distinguish shared and mixed outages.
type MirrorFailures []error

func (f MirrorFailures) Error() string { return errors.Join(f.Unwrap()...).Error() }
func (f MirrorFailures) Unwrap() []error {
	return append(slices.Clip(f), nodedirectory.ErrExpired)
}

// Each pass spends the same budget on live mirrors, recovery and static releases.
type mirrorPass struct {
	seen      map[string]bool
	attempts  int
	committed *nodedirectory.Cursor
	failures  []error
}

func (pass *mirrorPass) canRead(ctx context.Context) bool {
	return pass.attempts < MirrorsPerRefresh && ctx.Err() == nil
}

func (pass *mirrorPass) unresolvedAliasResult(mirrors []string) aliasSearchResult {
	if len(pass.failures) != 0 {
		return aliasSearchIncomplete
	}
	for _, address := range mirrors {
		if !pass.seen[address] {
			return aliasSearchIncomplete
		}
	}
	return aliasNotFound
}

func (directory *Directory) tryMirrors(ctx context.Context, cycle *refreshCycle) error {
	if !directory.hasRefreshSource() {
		return blocked(Unprovisioned, nil)
	}
	pass := mirrorPass{seen: make(map[string]bool, MirrorsPerRefresh)}
	if done, err := directory.probeTier(ctx, cycle, &pass, mirrorTierLive); done || err != nil {
		return err
	}
	// Static releases restore availability only when every live read failed.
	if pass.committed == nil && pass.canRead(ctx) {
		if done, err := directory.probeTier(ctx, cycle, &pass, mirrorTierFallback); done || err != nil {
			return err
		}
	}
	if pass.committed == nil {
		return MirrorFailures(pass.failures)
	}
	directory.mu.Lock()
	defer directory.mu.Unlock()
	// A partial read establishes availability but cannot establish absence.
	if cycle.networkGeneration == directory.networkGeneration {
		result := pass.unresolvedAliasResult(directory.config.Mirrors)
		directory.recordAliasRetriesLocked(cycle.targets(), result, directory.config.Now())
	}
	directory.finishLocked(cycle, nil)
	return nil
}

func (directory *Directory) probeTier(ctx context.Context, cycle *refreshCycle, pass *mirrorPass, tier string) (bool, error) {
	sources := directory.config.Mirrors
	if tier == mirrorTierFallback {
		sources = directory.config.FallbackMirrors
	}
	mirrors, err := directory.orderedTier(sources)
	if err != nil {
		return false, err
	}
	var reachable string
	var retryAt time.Time
	for _, address := range mirrors {
		if pass.seen[address] {
			continue
		}
		if !pass.canRead(ctx) {
			return false, nil
		}
		pass.seen[address] = true
		active := cycle.origin != periodicRefresh || pass.committed != nil
		read := mirrorRead{address: address, tier: tier, noCache: tier == mirrorTierLive && active}
		if directory.probe(ctx, cycle, pass, read) {
			return true, nil
		}
		if tier == mirrorTierLive && pass.committed != nil && len(pass.failures) == 0 {
			reachable = address
			retryAt = directory.config.Now().Add(initialIncompleteRetry)
		}
	}
	// A reachable mirror may catch up while an alternative times out.
	// An immediate failure leaves that retry to the next targeted pass.
	if reachable != "" && len(pass.failures) > 0 && pass.canRead(ctx) && !directory.config.Now().Before(retryAt) {
		retry := mirrorRead{address: reachable, tier: tier, noCache: true}
		return directory.probe(ctx, cycle, pass, retry), nil
	}
	return false, nil
}

// An alias-only pass cannot spend another request after the last interested
// join wins. A scheduled or explicitly shared maintenance pass keeps its budget.
func (directory *Directory) finishIfAbandoned(cycle *refreshCycle) bool {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	if cycle.maintenance {
		return false
	}
	for _, demand := range cycle.searches {
		if demand.active() {
			return false
		}
	}
	directory.refreshing = nil
	directory.notifySchedule()
	close(cycle.done)
	return true
}

func (directory *Directory) probe(ctx context.Context, cycle *refreshCycle, pass *mirrorPass, read mirrorRead) bool {
	if directory.finishIfAbandoned(cycle) {
		return true
	}
	pass.attempts++
	snapshot, err := directory.fetchMirror(ctx, read, pass.committed)
	if err != nil {
		pass.failures = append(pass.failures, err)
		return false
	}
	cursor := snapshot.Cursor()
	pass.committed = &cursor
	return directory.finishIfIdle(cycle, snapshot)
}

func (directory *Directory) fetchMirror(ctx context.Context, read mirrorRead, committed *nodedirectory.Cursor) (nodedirectory.Snapshot, error) {
	request, cancel := context.WithTimeout(ctx, MirrorTimeout)
	started := directory.config.Now()
	stage := refreshStageFetch
	data, err := directory.readMirror(request, read)
	cancel()
	var snapshot nodedirectory.Snapshot
	if err == nil {
		stage = refreshStageVerify
		snapshot, err = nodedirectory.Verify(data, directory.config.Network, directory.config.Roots)
	}
	if err == nil {
		stage = refreshStageInstall
		// Skip redundant durable lock/write passes when another mirror in
		// this same cycle already committed the exact same signed cursor.
		if committed != nil && snapshot.Cursor() == *committed {
			if !snapshot.Usable(directory.config.Now(), nodedirectory.DefaultGrace) {
				err = nodedirectory.ErrExpired
			}
		} else {
			err = directory.install(ctx, snapshot)
		}
	}
	if err == nil {
		stage = refreshStageAccepted
	}
	finished := directory.config.Now()
	directory.emitMirrorAttempt(finished, read, stage, snapshot, finished.Sub(started), err)
	return snapshot, err
}
