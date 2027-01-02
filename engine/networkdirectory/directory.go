// Package networkdirectory owns signed network snapshots, bounded refresh and
// durable rollback protection. It never imports built-in infrastructure.
package networkdirectory

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/nodedirectory"
)

const (
	RefreshTimeout        = 6 * time.Second
	MirrorTimeout         = 2 * time.Second
	RefreshInterval       = 6 * time.Hour
	MinimumBackoff        = 30 * time.Second
	MaximumBackoff        = 30 * time.Minute
	MaximumTriggerBackoff = 5 * time.Minute
	ExplicitRetryCooldown = MinimumBackoff
	MaximumMirrors        = 8
	MirrorsPerRefresh     = 3
	maxBackoffShift       = 10
	maxScheduleSleep      = RefreshInterval

	refreshStageFetch    = "fetch"
	refreshStageVerify   = "verify"
	refreshStageInstall  = "install"
	refreshStageAccepted = "accepted"

	mirrorTierLive     = "live"
	mirrorTierFallback = "fallback"
)

// RefreshMode controls background mirror polling for a Directory.
// Explicit Refresh and LookupAliases calls always use configured mirrors
// regardless of RefreshMode.
// Values are ordered from least to most restrictive; callers should use Narrow
// rather than relying on numeric ordering directly.
type RefreshMode uint8

const (
	// RefreshPeriodic polls configured mirrors on startup and then every RefreshInterval.
	RefreshPeriodic RefreshMode = iota
	// RefreshWhenExpired keeps a fresh embedded or cached snapshot without startup
	// network traffic, polling mirrors once its pre-grace validity expires (entering
	// the DefaultGrace window while local trust remains usable) or local trust is missing.
	RefreshWhenExpired
	// RefreshManual disables background polling while keeping configured mirrors
	// available for explicit Refresh and LookupAliases calls.
	RefreshManual
)

// Narrow returns the more restrictive background refresh mode between mode and other.
func (mode RefreshMode) Narrow(other RefreshMode) RefreshMode {
	if other > mode {
		return other
	}
	return mode
}

type Config struct {
	Network         string
	Roots           []nodedirectory.Root
	Embedded        []byte
	Mirrors         []string
	FallbackMirrors []string
	RefreshMode     RefreshMode
	Cache           Cache
	Fetch           func(*http.Request) ([]byte, error)
	Now             func() time.Time
	Order           func(int) []int
	Diagnostics     diagnostics.Sink

	// RefreshAfter delays background traffic until a command learns its
	// routing requirements. The first value can only narrow RefreshMode.
	// Closing without a value leaves the directory in manual mode.
	RefreshAfter <-chan RefreshMode
}

type Directory struct {
	config            Config
	mu                sync.Mutex
	refreshMode       RefreshMode
	current           nodedirectory.Snapshot
	highest           nodedirectory.Cursor
	refreshing        *refreshCycle
	refreshID         uint64
	nextRefresh       time.Time
	earliestTrigger   time.Time
	explicitRetryAt   time.Time
	networkGeneration uint64
	scheduleChanged   chan struct{}
	changed           chan struct{}
	aliasRetries      map[string]aliasRetry
	failures          uint
	unchangedTriggers uint
	triggerPending    bool
	lastError         error
	ctx               context.Context
	cancel            context.CancelFunc
	done              chan struct{}
}

func validMirrorURL(raw string) bool {
	address, err := url.Parse(raw)
	return err == nil && address.Scheme == "https" && address.Host != "" && address.User == nil && address.Fragment == ""
}

func (directory *Directory) hasRefreshSource() bool {
	return len(directory.config.Roots) > 0 && len(directory.config.Mirrors)+len(directory.config.FallbackMirrors) > 0
}

func New(config Config) (*Directory, error) {
	directory, err := openDirectory(context.Background(), config)
	if err != nil {
		return nil, err
	}
	if directory.config.RefreshMode == RefreshManual || !directory.hasRefreshSource() {
		// Keep verified local trust usable and mirrors available for explicit
		// calls without starting a background polling loop.
		close(directory.done)
		return directory, nil
	}
	if config.RefreshAfter != nil {
		directory.refreshMode = RefreshManual
	} else {
		directory.initSchedule()
	}
	go directory.run()
	return directory, nil
}

func (directory *Directory) initSchedule() {
	if directory.refreshMode != RefreshWhenExpired {
		return
	}
	// Schedule at pre-grace expiry (TrustedUntil(0)) so background refresh runs
	// during the DefaultGrace buffer while local trust is still usable for ICE.
	now := directory.config.Now()
	if directory.current.Usable(now, 0) {
		directory.nextRefresh = directory.current.TrustedUntil(0)
	}
}

// backgroundMaintenanceActiveLocked reports whether background polling owns
// failure backoff and network-change recovery at now. RefreshManual has no
// background loop, and RefreshWhenExpired stays silent while local trust is
// fresh (pre-grace), so failures in those states throttle explicit callers
// without starting background polling.
func (directory *Directory) backgroundMaintenanceActiveLocked(now time.Time) bool {
	switch directory.refreshMode {
	case RefreshPeriodic:
		return true
	case RefreshWhenExpired:
		return !directory.current.Usable(now, 0)
	default:
		return false
	}
}

func (directory *Directory) nextPeriodicRefreshLocked(now time.Time) time.Time {
	switch directory.refreshMode {
	case RefreshManual:
		return time.Time{}
	case RefreshWhenExpired:
		if directory.current.Usable(now, 0) {
			return directory.current.TrustedUntil(0)
		}
	}
	return now.Add(RefreshInterval)
}

// scheduleWaitLocked bounds each monotonic timer sleep to maxScheduleSleep.
// Go timers pause during OS sleep on Linux/macOS while snapshot expiry tracks
// wall time, so multi-week RefreshWhenExpired waits would otherwise drift past
// DefaultGrace; early wakes hit now.Before(nextRefresh) without network I/O.
func (directory *Directory) scheduleWaitLocked() time.Duration {
	if directory.nextRefresh.IsZero() {
		return 0
	}
	return min(max(0, directory.nextRefresh.Sub(directory.config.Now())), maxScheduleSleep)
}

type ProbePolicy uint8

const (
	LocalOnly ProbePolicy = iota
	RefreshIfNeeded
)

// ProbeSnapshot reads the same signed history as a transfer. Neither accepting
// the embedded snapshot nor refreshing expired data may advance the on-disk
// rollback cursor for a diagnostic invocation.
func ProbeSnapshot(ctx context.Context, config Config, policy ProbePolicy) (nodedirectory.Snapshot, error) {
	memory := &MemoryCache{}
	if config.Cache != nil {
		record, err := config.Cache.Load(ctx)
		if err != nil {
			return nodedirectory.Snapshot{}, blocked(TrustStateUnreadable, err)
		}
		memory.record = record.clone()
	}
	config.Cache = memory
	directory, err := openDirectory(ctx, config)
	if err != nil {
		return nodedirectory.Snapshot{}, err
	}
	// There is no maintenance loop. Close still has to join a refresh if
	// the caller cancels while a mirror request is in flight.
	close(directory.done)
	defer directory.Close()
	if len(directory.config.Roots) == 0 {
		// Without trust roots no local or remote snapshot can be verified;
		// keep root-only offline configs below so they still distinguish
		// local expiry from missing or future-dated snapshots.
		return nodedirectory.Snapshot{}, blocked(Unprovisioned, nil)
	}
	snapshot, usable := directory.Snapshot()
	if usable {
		return snapshot, nil
	}
	if policy != RefreshIfNeeded || !directory.hasRefreshSource() {
		// A clock behind the issue date also makes a snapshot unusable.
		if snapshot.Cursor().Generation == 0 || directory.config.Now().Before(snapshot.TrustedUntil(nodedirectory.DefaultGrace)) {
			return nodedirectory.Snapshot{}, blocked(SnapshotUnavailable, nil)
		}
		return nodedirectory.Snapshot{}, nodedirectory.ErrExpired
	}
	// Mirror exhaustion includes ErrExpired even when all requests failed.
	// Preserve the refresh phase separately from local trust and freshness.
	if err := directory.Refresh(ctx); err != nil {
		if ctx.Err() != nil {
			return nodedirectory.Snapshot{}, ctx.Err()
		}
		if problem, ok := errors.AsType[*UnavailableError](err); ok && problem.Reason == SnapshotUnavailable {
			err = problem.Cause
		}
		return nodedirectory.Snapshot{}, blocked(RefreshFailed, err)
	}
	snapshot, usable = directory.Snapshot()
	if !usable {
		return nodedirectory.Snapshot{}, nodedirectory.ErrExpired
	}
	return snapshot, nil
}

func openDirectory(parent context.Context, config Config) (*Directory, error) {
	if config.Network == "" || len(config.Mirrors)+len(config.FallbackMirrors) > MaximumMirrors || config.RefreshMode > RefreshManual {
		return nil, blocked(InvalidConfiguration, nodedirectory.ErrFormat)
	}
	for _, mirror := range config.Mirrors {
		if !validMirrorURL(mirror) {
			return nil, blocked(InvalidConfiguration, nodedirectory.ErrFormat)
		}
	}
	for _, mirror := range config.FallbackMirrors {
		if !validMirrorURL(mirror) {
			return nil, blocked(InvalidConfiguration, nodedirectory.ErrFormat)
		}
	}
	config.Roots = slices.Clone(config.Roots)
	for index := range config.Roots {
		config.Roots[index].Key = slices.Clone(config.Roots[index].Key)
	}
	config.Embedded = slices.Clone(config.Embedded)
	config.Mirrors = slices.Clone(config.Mirrors)
	config.FallbackMirrors = slices.Clone(config.FallbackMirrors)
	if config.Cache == nil {
		config.Cache = &MemoryCache{}
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Fetch == nil {
		config.Fetch = fetch
	}
	if config.Order == nil {
		config.Order = rand.Perm
	}
	ctx, cancel := context.WithCancel(parent)
	directory := &Directory{
		config: config, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		refreshMode:     config.RefreshMode,
		scheduleChanged: make(chan struct{}, 1), changed: make(chan struct{}),
		aliasRetries: make(map[string]aliasRetry),
	}
	record, err := config.Cache.Load(ctx)
	if err != nil {
		cancel()
		return nil, blocked(TrustStateUnreadable, err)
	}
	if len(record.Envelope) > 0 {
		snapshot, err := nodedirectory.Verify(record.Envelope, config.Network, config.Roots)
		if err != nil || snapshot.Cursor() != record.Cursor {
			cancel()
			return nil, blocked(TrustStateInvalid, errors.Join(nodedirectory.ErrRollback, err))
		}
		directory.current, directory.highest = snapshot, record.Cursor
	} else if record.Cursor.Generation != 0 {
		cancel()
		return nil, blocked(TrustStateInvalid, nodedirectory.ErrRollback)
	}
	if len(config.Embedded) > 0 {
		// An expired embedded export is still verifiable history. It cannot
		// displace a newer cached generation, even after that cache expires.
		snapshot, err := nodedirectory.Verify(config.Embedded, config.Network, config.Roots)
		if err != nil {
			cancel()
			return nil, blocked(InvalidConfiguration, err)
		}
		if err := directory.commit(ctx, snapshot); err != nil && !errors.Is(err, nodedirectory.ErrRollback) {
			cancel()
			return nil, err
		}
	}
	return directory, nil
}

// Changed closes on a new snapshot, a network change or shutdown. Subscribe
// before inspecting the snapshot so an install cannot race the wait.
func (directory *Directory) Changed() <-chan struct{} {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	return directory.changed
}

// Both newly installed nodes and a network change can invalidate a previous
// search. Reset the lookup backoff before waking alias and bootstrap waiters.
func (directory *Directory) notifyChangeLocked() {
	clear(directory.aliasRetries)
	close(directory.changed)
	directory.changed = make(chan struct{})
}

func (directory *Directory) Snapshot() (nodedirectory.Snapshot, bool) {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	return directory.current, directory.current.Usable(directory.config.Now(), nodedirectory.DefaultGrace)
}

func (directory *Directory) install(ctx context.Context, next nodedirectory.Snapshot) error {
	if !next.Usable(directory.config.Now(), nodedirectory.DefaultGrace) {
		return nodedirectory.ErrExpired
	}
	return directory.commit(ctx, next)
}

func (directory *Directory) commit(ctx context.Context, next nodedirectory.Snapshot) error {
	var rejected error
	record, err := directory.config.Cache.Update(ctx, func(previous Record) (Record, error) {
		if err := nodedirectory.Compare(previous.Cursor, next.Cursor()); err != nil {
			rejected = err
			return Record{}, err
		}
		aliases, err := nodedirectory.RetainAliases(previous.Aliases, next)
		if err != nil {
			rejected = err
			return Record{}, err
		}
		return Record{Cursor: next.Cursor(), Envelope: next.Envelope(), Aliases: aliases}, nil
	})
	if err != nil {
		if rejected != nil {
			return rejected
		}
		return blocked(TrustStateUnwritable, err)
	}
	directory.mu.Lock()
	defer directory.mu.Unlock()
	if err := nodedirectory.Compare(directory.highest, next.Cursor()); err != nil {
		return err
	}
	if directory.highest != record.Cursor {
		directory.notifyChangeLocked()
	}
	directory.current, directory.highest = next, record.Cursor
	return nil
}

// Refresh starts an active read or joins the pass already in flight.
// A release snapshot remains a fallback when no live mirror is reachable.
// Caller cancellation stops waiting, not an update another task also needs.
func (directory *Directory) Refresh(ctx context.Context) error {
	return directory.requestRefresh(ctx, explicitRefresh, aliasDemand{})
}

// TriggerRefresh advances periodic maintenance after an all-cooled plan or
// admission refusal. Bursts coalesce into one fetch, and repeated triggered
// fetches that observe an unchanged cursor back off up to MaximumTriggerBackoff.
func (directory *Directory) TriggerRefresh() {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	if directory.refreshMode == RefreshManual || !directory.hasRefreshSource() {
		return
	}
	if directory.refreshing != nil || directory.failures != 0 {
		return
	}
	target := directory.earliestTrigger
	if directory.explicitRetryAt.After(target) {
		target = directory.explicitRetryAt
	}
	if !target.Before(directory.nextRefresh) {
		return
	}
	directory.nextRefresh = target
	directory.triggerPending = true
	directory.notifySchedule()
}

// NetworkChanged invalidates failure and unchanged-trigger backoff accumulated
// on a previous network generation so recovery does not wait behind stale outages.
func (directory *Directory) NetworkChanged() {
	directory.mu.Lock()
	if directory.ctx.Err() != nil || !directory.hasRefreshSource() {
		directory.mu.Unlock()
		return
	}
	now := directory.config.Now()
	hadExplicitCooldown := now.Before(directory.explicitRetryAt)
	directory.explicitRetryAt = time.Time{}
	directory.networkGeneration++
	directory.notifyChangeLocked()
	directory.unchangedTriggers = 0
	if earliest := now.Add(MinimumBackoff); directory.earliestTrigger.After(earliest) {
		directory.earliestTrigger = earliest
		if directory.triggerPending && directory.nextRefresh.After(earliest) {
			directory.nextRefresh = earliest
			directory.notifySchedule()
		}
	}
	// A TriggerRefresh queued behind a prior explicit failure cooldown must not
	// remain delayed by an outage from the previous network generation.
	if hadExplicitCooldown && directory.triggerPending && directory.nextRefresh.After(directory.earliestTrigger) {
		directory.nextRefresh = directory.earliestTrigger
		directory.notifySchedule()
	}
	previousFailures := directory.failures
	if previousFailures == 0 {
		directory.mu.Unlock()
		return
	}
	directory.failures = 0
	directory.triggerPending = false
	if directory.backgroundMaintenanceActiveLocked(now) {
		directory.nextRefresh = now
	} else {
		directory.nextRefresh = directory.nextPeriodicRefreshLocked(now)
	}
	// Sink.Emit is strictly nonblocking; emit under mu so Close stays ordered after publication.
	directory.emitBackoffReset(now, previousFailures)
	directory.notifySchedule()
	directory.mu.Unlock()
}

func (directory *Directory) notifySchedule() {
	select {
	case directory.scheduleChanged <- struct{}{}:
	default:
	}
}

func (directory *Directory) emitBackoffReset(now time.Time, previousFailures uint) {
	if !directory.config.Diagnostics.Enabled() {
		return
	}
	directory.config.Diagnostics.Emit(diagnostics.New("network_directory_backoff_reset", diagnostics.Fields{
		"network":           diagnostics.Text(directory.config.Network),
		"previous_failures": diagnostics.Uint(uint64(previousFailures)),
		"reason":            diagnostics.Text("network_changed"),
	}).At(now))
}

func (directory *Directory) emitRefreshDeferred(now time.Time, err *UnavailableError) {
	if !directory.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{
		"network": diagnostics.Text(directory.config.Network),
		"reason":  diagnostics.Text(string(err.Reason)),
	}
	if !err.RetryAt.IsZero() {
		fields["retry_at"] = diagnostics.Text(err.RetryAt.UTC().Format(time.RFC3339Nano))
	}
	directory.config.Diagnostics.Emit(diagnostics.New("network_directory_refresh_deferred", fields).At(now))
}

func (directory *Directory) emitRefreshCompleted(now time.Time, cursor nodedirectory.Cursor, failures, unchangedTriggers uint, nextRefresh, earliestTrigger, explicitRetryAt time.Time, err error) {
	if !directory.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{
		"network":    diagnostics.Text(directory.config.Network),
		"generation": diagnostics.Uint(cursor.Generation),
		"serial":     diagnostics.Uint(cursor.Serial),
		"failures":   diagnostics.Uint(uint64(failures)),
		"refresh_id": diagnostics.Uint(directory.refreshID),
		"origin":     diagnostics.Text(string(directory.refreshing.origin)),
	}
	if !nextRefresh.IsZero() {
		fields["next_refresh"] = diagnostics.Text(nextRefresh.UTC().Format(time.RFC3339Nano))
	}
	if err == nil && unchangedTriggers > 0 {
		fields["unchanged_triggers"] = diagnostics.Uint(uint64(unchangedTriggers))
		fields["earliest_trigger"] = diagnostics.Text(earliestTrigger.UTC().Format(time.RFC3339Nano))
	}
	if !explicitRetryAt.IsZero() {
		fields["retry_at"] = diagnostics.Text(explicitRetryAt.UTC().Format(time.RFC3339Nano))
	}
	if err != nil {
		fields["error"] = diagnostics.Text(err.Error())
	}
	directory.config.Diagnostics.Emit(diagnostics.New("network_directory_refresh_completed", fields).At(now))
}

func (directory *Directory) emitMirrorAttempt(now time.Time, read mirrorRead, stage string, snapshot nodedirectory.Snapshot, duration time.Duration, err error) {
	if !directory.config.Diagnostics.Enabled() {
		return
	}
	cursor := snapshot.Cursor()
	fields := diagnostics.Fields{
		"network":       diagnostics.Text(directory.config.Network),
		"mirror":        diagnostics.Text(read.address),
		"tier":          diagnostics.Text(read.tier),
		"refresh_id":    diagnostics.Uint(directory.refreshID),
		"http_no_cache": diagnostics.Bool(read.noCache),
		"stage":         diagnostics.Text(stage),
		"generation":    diagnostics.Uint(cursor.Generation),
		"serial":        diagnostics.Uint(cursor.Serial),
		"duration_ms":   diagnostics.Millis(max(duration, 0)),
	}
	if trustedUntil := snapshot.TrustedUntil(nodedirectory.DefaultGrace); !trustedUntil.IsZero() {
		fields["trusted_until"] = diagnostics.Text(trustedUntil.UTC().Format(time.RFC3339Nano))
	}
	if err != nil {
		fields["error"] = diagnostics.Text(err.Error())
	}
	directory.config.Diagnostics.Emit(diagnostics.New("network_directory_refresh", fields).At(now))
}

func (directory *Directory) run() {
	defer close(directory.done)
	if ready := directory.config.RefreshAfter; ready != nil {
		select {
		case <-directory.ctx.Done():
			return
		case demand, ok := <-ready:
			if !ok || demand >= RefreshManual {
				return
			}
			directory.mu.Lock()
			directory.refreshMode = directory.config.RefreshMode.Narrow(demand)
			directory.initSchedule()
			directory.mu.Unlock()
		}
	}
	directory.mu.Lock()
	delay := directory.scheduleWaitLocked()
	directory.mu.Unlock()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-directory.ctx.Done():
			return
		case <-timer.C:
		case <-directory.scheduleChanged:
		}
		_ = directory.requestRefresh(directory.ctx, periodicRefresh, aliasDemand{})
		directory.mu.Lock()
		// Reading the schedule consumes all changes published before this lock.
		select {
		case <-directory.scheduleChanged:
		default:
		}
		delay := directory.scheduleWaitLocked()
		directory.mu.Unlock()
		timer.Reset(delay)
	}
}

func (directory *Directory) Close() {
	directory.mu.Lock()
	directory.cancel()
	directory.notifyChangeLocked()
	refreshing := directory.refreshing
	directory.mu.Unlock()
	<-directory.done
	if refreshing != nil {
		<-refreshing.done
	}
}
