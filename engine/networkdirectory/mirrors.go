package networkdirectory

import (
	"context"
	"errors"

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
	revalidate    bool
}

func (read mirrorRead) allowsCachedLive() bool {
	return read.tier == mirrorTierLive && !read.revalidate
}

func (directory *Directory) nextRead(cycle *refreshCycle, address, tier string) mirrorRead {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	return mirrorRead{address: address, tier: tier, revalidate: tier == mirrorTierLive && cycle.goal != maintainDirectory}
}

// A cached response can arrive after another caller has strengthened the goal.
// Prefer an independent live mirror, but reserve the last attempt for the
// known reachable source, regardless of how many more mirrors are configured.
type mirrorPlan struct {
	pending   []string
	seen      map[string]struct{}
	remaining int
	retry     string
}

func (plan *mirrorPlan) next() (string, bool) {
	if plan.remaining == 0 {
		return "", false
	}
	for len(plan.pending) > 0 && (plan.retry == "" || plan.remaining > 1) {
		address := plan.pending[0]
		plan.pending = plan.pending[1:]
		if _, duplicate := plan.seen[address]; duplicate {
			continue
		}
		plan.seen[address] = struct{}{}
		plan.remaining--
		return address, true
	}
	if plan.retry == "" {
		return "", false
	}
	address := plan.retry
	plan.retry = ""
	plan.remaining--
	return address, true
}

func (directory *Directory) tryMirrors(ctx context.Context, cycle *refreshCycle) error {
	if len(directory.config.Roots) == 0 {
		return blocked(Unprovisioned, nil)
	}
	plan := mirrorPlan{remaining: MirrorsPerRefresh, seen: make(map[string]struct{}, MirrorsPerRefresh)}
	var committed *nodedirectory.Cursor
	var failures []error
	var confirmed bool
	for _, tier := range []string{mirrorTierLive, mirrorTierFallback} {
		sources := directory.config.Mirrors
		if tier == mirrorTierFallback {
			// A static release cannot improve a reachable live mirror.
			if committed != nil || ctx.Err() != nil {
				break
			}
			sources = directory.config.FallbackMirrors
		}
		mirrors, err := directory.orderedTier(sources)
		if err != nil {
			return err
		}
		plan.pending = mirrors
		for ctx.Err() == nil {
			address, ok := plan.next()
			if !ok {
				break
			}
			read := directory.nextRead(cycle, address, tier)
			snapshot, err := directory.fetchMirror(ctx, read, committed)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			cursor := snapshot.Cursor()
			committed = &cursor
			if directory.finishIfResolved(cycle, read, snapshot) {
				return nil
			}
			if read.allowsCachedLive() {
				plan.retry = address
			} else {
				confirmed = true
			}
		}
	}
	// A usable provisional snapshot can unblock sharing, but is insufficient
	// evidence for a successful explicit refresh or a cached negative lookup.
	if confirmed {
		directory.mu.Lock()
		directory.finishLocked(cycle, nil)
		directory.mu.Unlock()
		return nil
	}
	if committed != nil {
		return errors.Join(append(failures, errRevalidationIncomplete)...)
	}
	return errors.Join(append(failures, nodedirectory.ErrExpired)...)
}

var errRevalidationIncomplete = errors.New("live directory revalidation incomplete")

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
