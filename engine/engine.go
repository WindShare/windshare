package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/engine/internal/nativeconnectivity"
	"github.com/windshare/windshare/engine/internal/networkruntime"
	"github.com/windshare/windshare/engine/internal/pairing"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/relaysetup"
)

const (
	DefaultCleanupTimeout                                 = 20 * time.Second
	DefaultObservationCapacity observationstream.Capacity = 256
	applicationIdentityBytes                              = 16
)

var ErrClosed = errors.New("engine is closed")

// UnreleasedResourcesError identifies authority still charged after all tasks
// have settled. It prevents an ownership defect from becoming a clean shutdown.
type UnreleasedResourcesError struct {
	CatalogUsage catalog.ResourceUsage
	CacheBytes   uint64
	cause        error
}

func (failure *UnreleasedResourcesError) Error() string {
	return fmt.Sprintf("engine shutdown retained catalog usage %+v and %d cached bytes", failure.CatalogUsage, failure.CacheBytes)
}

func (failure *UnreleasedResourcesError) Unwrap() error { return failure.cause }

func (failure *UnreleasedResourcesError) isStructuralShutdownError() bool { return failure != nil }

// structuralShutdownError tags engine shutdown invariant failures outside
// UnreleasedResourcesError (such as leaked revision or receive capacity) so
// DescribeFailure classifies them as FailureUnexpected ahead of any co-joined
// *TaskCleanupError without obscuring errors.Is/errors.As inspection.
type structuralShutdownError struct {
	err error
}

func wrapStructuralShutdownError(err error) error {
	if err == nil {
		return nil
	}
	return &structuralShutdownError{err: err}
}

func (failure *structuralShutdownError) Error() string {
	if failure == nil || failure.err == nil {
		return ""
	}
	return failure.err.Error()
}

func (failure *structuralShutdownError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.err
}

func (failure *structuralShutdownError) isStructuralShutdownError() bool {
	return failure != nil && failure.err != nil
}

func isStructuralShutdownError(cause error) bool {
	structural, ok := errors.AsType[interface {
		error
		isStructuralShutdownError() bool
	}](cause)
	return ok && structural.isStructuralShutdownError()
}

// TaskCleanupError identifies a task's local resource cleanup failure recorded
// during task completion and surfaced by Engine.Close, keeping task-scoped
// cleanup faults distinguishable from engine-level structural shutdown failures
// (such as UnreleasedResourcesError, pool close errors, or close cancellation).
type TaskCleanupError struct {
	TaskID TaskID
	Err    error
}

func (failure *TaskCleanupError) Error() string {
	if failure == nil {
		return ""
	}
	if failure.Err == nil {
		return fmt.Sprintf("task %s cleanup failed", failure.TaskID)
	}
	return fmt.Sprintf("task %s cleanup: %v", failure.TaskID, failure.Err)
}

func (failure *TaskCleanupError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.Err
}

func (failure *TaskCleanupError) taskCleanupError() *TaskCleanupError { return failure }

// WithoutTaskCleanupError returns err with any well-formed leaf
// *TaskCleanupError matching taskID (or any non-empty task ID when taskID is
// empty) removed from top-level errors.Join trees. Engine-level structural
// shutdown failures, other tasks' cleanup errors, malformed *TaskCleanupError
// values, and opaquely wrapped errors are preserved intact so callers fail
// closed while classifying only unreported shutdown errors.
func WithoutTaskCleanupError(err error, taskID TaskID) error {
	remaining, _ := excludeTaskCleanupError(err, taskID)
	return remaining
}

// IsOnlyTaskCleanupError reports whether err is non-nil and consists solely of
// one or more *TaskCleanupError values (optionally joined via errors.Join),
// failing closed if any engine-level structural shutdown failure or unknown
// error is present. When taskID is non-empty, every leaf *TaskCleanupError must
// also belong to taskID.
func IsOnlyTaskCleanupError(err error, taskID TaskID) bool {
	remaining, removed := excludeTaskCleanupError(err, taskID)
	return removed && remaining == nil
}

func excludeTaskCleanupError(err error, taskID TaskID) (error, bool) {
	if err == nil {
		return nil, false
	}
	if tagged, ok := err.(interface{ taskCleanupError() *TaskCleanupError }); ok {
		failure := tagged.taskCleanupError()
		if failure == nil || failure.TaskID == "" || failure.Err == nil {
			return err, false
		}
		if taskID == "" || failure.TaskID == taskID {
			return nil, true
		}
		return err, false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		var kept []error
		removed := false
		for _, child := range children {
			if child == nil {
				continue
			}
			childRemaining, childRemoved := excludeTaskCleanupError(child, taskID)
			if childRemoved {
				removed = true
			}
			if childRemaining != nil {
				kept = append(kept, childRemaining)
			}
		}
		if !removed {
			return err, false
		}
		switch len(kept) {
		case 0:
			return nil, true
		case 1:
			return kept[0], true
		default:
			return errors.Join(kept...), true
		}
	}
	return err, false
}

type managedTask interface {
	Stop(task.StopReason)
	Done() <-chan struct{}
}

type taskRegistration struct {
	task                 managedTask
	needsFrequentRefresh bool
}

// Engine owns aggregate capacity across its native operations, independently of
// other Engines in the process. Once Close begins,
// task admission stays closed even if a caller stops waiting for shutdown.
type Engine struct {
	relaySetup      *relaysetup.Service
	networkState    *networkstate.Watcher
	network         *networkruntime.Runtime
	diagnostics     diagnostics.Sink
	mu              sync.Mutex
	config          Config
	random          *lockedReader
	identity        string
	sequence        uint64
	revisions       *content.HandlePool
	catalog         *catalog.BudgetAccount
	cache           *contentflow.ProcessCacheBudget
	receiveCapacity *liveshare.ReceiveCapacity
	senderControls  relayset.SenderControls
	pickups         pairing.Pool
	connectivity    *nativeconnectivity.Capacity
	tasks           map[task.ID]taskRegistration
	refreshUsers    int
	closing         bool
	closed          chan struct{}
	closeErr        error
	cleanupErrors   []error
}

func New(config Config) (*Engine, error) {
	if config.Clock == nil {
		config.Clock = relayset.SystemClock{}
	}
	if config.Random == nil {
		config.Random = rand.Reader
	}
	if config.CleanupTimeout == 0 {
		config.CleanupTimeout = DefaultCleanupTimeout
	}
	if config.ObservationCapacity == 0 {
		config.ObservationCapacity = DefaultObservationCapacity
	}
	if config.CleanupTimeout < 0 || config.ObservationCapacity < 0 {
		return nil, errors.New("engine cleanup timeout and observation capacity must be positive")
	}
	if config.RevisionCapacity.Limits == (content.CapacityLimits{}) {
		config.RevisionCapacity.Limits = content.DefaultProcessCapacityLimits()
	}
	if config.RevisionCapacity.RetryAfter == 0 {
		config.RevisionCapacity.RetryAfter = content.DefaultCapacityRetryAfter
	}
	if config.CatalogLimits == (catalog.BudgetLimits{}) {
		config.CatalogLimits = catalog.DefaultProcessBudgetLimits()
	}
	if config.CacheBytes == 0 {
		config.CacheBytes = contentflow.DefaultProcessBlockCacheBytes
	}
	networkState := networkstate.NewWatcher(networkstate.WatcherConfig{Now: config.Clock.Now})
	connectivity := nativeconnectivity.NewCapacity(nativepeer.AdmissionClock{Now: config.Clock.Now}, networkState)
	catalogBudget, err := catalog.NewBudgetAccount("engine-process", config.CatalogLimits)
	if err != nil {
		return nil, err
	}
	cacheBudget, err := contentflow.NewProcessCacheBudget(config.CacheBytes)
	if err != nil {
		return nil, err
	}
	revisions, err := content.NewHandlePool(config.RevisionCapacity)
	if err != nil {
		return nil, err
	}
	receiveCapacity, err := liveshare.NewReceiveCapacity(config.ReceiveCapacity)
	if err != nil {
		_ = revisions.Close()
		return nil, err
	}
	random := &lockedReader{reader: config.Random}
	var identity [applicationIdentityBytes]byte
	if _, err = io.ReadFull(random, identity[:]); err != nil {
		_ = receiveCapacity.Close()
		_ = revisions.Close()
		return nil, fmt.Errorf("create engine identity: %w", err)
	}
	engineID := hex.EncodeToString(identity[:])
	engineDiagnostics := config.Diagnostics.Bind(diagnostics.Scope{EngineID: engineID})
	network, err := networkruntime.New(config.Network, config.Clock.Now, engineID, engineDiagnostics, networkState)
	if err != nil {
		networkState.Close()
		_ = receiveCapacity.Close()
		_ = revisions.Close()
		return nil, err
	}
	config.RelaySetup.Diagnostics = engineDiagnostics
	return &Engine{
		pickups: pairing.Pool{
			Directory: pairing.NewDirectory(config.Network),
			CurrentAccount: func() pairing.TicketSource {
				if session := network.Accounts().Pickup(); session != nil {
					return session
				}
				return nil
			},
		},
		networkState: networkState,
		network:      network,
		diagnostics:  engineDiagnostics,
		relaySetup:   relaysetup.New(config.RelaySetup),
		config:       config, random: random, identity: engineID,
		revisions: revisions, catalog: catalogBudget, cache: cacheBudget, connectivity: connectivity,
		receiveCapacity: receiveCapacity,
		tasks:           make(map[task.ID]taskRegistration), closed: make(chan struct{}),
	}, nil
}

// Planning and running tasks overlap. Only the first and last users change
// the cadence of optional discovery. Idle shares still belong to shutdown.
func (engine *Engine) acquireRefreshDemandLocked() {
	engine.refreshUsers++
	if engine.refreshUsers == 1 {
		engine.network.SetActivity(networkruntime.Active)
	}
}

func (engine *Engine) releaseRefreshDemandLocked() {
	engine.refreshUsers--
	if engine.refreshUsers == 0 {
		engine.network.SetActivity(networkruntime.Idle)
	}
}

func (engine *Engine) setTaskRefreshDemand(id task.ID, active bool) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	entry, ok := engine.tasks[id]
	if !ok || entry.needsFrequentRefresh == active {
		return
	}
	entry.needsFrequentRefresh = active
	engine.tasks[id] = entry
	if active {
		engine.acquireRefreshDemandLocked()
	} else {
		engine.releaseRefreshDemandLocked()
	}
}

func start[T any](engine *Engine, ctx context.Context, run func(context.Context, task.Control) task.Completion[T]) (*Task[T], error) {
	return startWorkflow(engine, ctx, "", diagnostics.Sink{}, run)
}

func (engine *Engine) nextTaskIDLocked() task.ID {
	engine.sequence++
	return task.ID(fmt.Sprintf("%s:%d", engine.identity, engine.sequence))
}

func startWorkflow[T any](engine *Engine, ctx context.Context, workflow string, diagnosticSink diagnostics.Sink, run func(context.Context, task.Control) task.Completion[T]) (*Task[T], error) {
	if ctx == nil {
		return nil, errors.New("task context is nil")
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if engine.closing {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := engine.nextTaskIDLocked()
	var project func(task.Observation, func(task.Observation) bool) bool
	if workflow != "" {
		project = func(value task.Observation, emit func(task.Observation) bool) bool {
			return translateWorkflowEvent(workflow, value, emit)
		}
	}
	current, err := task.Start(ctx, task.Config[T]{
		ID: id, Now: engine.config.Clock.Now, Random: engine.random,
		Diagnostics:         diagnosticSink.Bind(diagnostics.Scope{EngineID: engine.identity, TaskID: string(id), Workflow: workflow}),
		CleanupTimeout:      engine.config.CleanupTimeout,
		ObservationCapacity: engine.config.ObservationCapacity,
		Project:             project,
		Run: func(ctx context.Context, control task.Control) task.Completion[T] {
			result := run(ctx, control)
			result.Settlement = result.Checked()
			return result
		},
		Completed: func(localCleanupErr error) {
			engine.mu.Lock()
			if engine.tasks[id].needsFrequentRefresh {
				engine.releaseRefreshDemandLocked()
			}
			delete(engine.tasks, id)
			if localCleanupErr != nil {
				engine.cleanupErrors = append(engine.cleanupErrors, &TaskCleanupError{TaskID: id, Err: localCleanupErr})
			}
			engine.mu.Unlock()
		},
	})
	if err != nil {
		return nil, err
	}
	engine.tasks[id] = taskRegistration{task: current, needsFrequentRefresh: true}
	engine.acquireRefreshDemandLocked()
	return &Task[T]{current: current}, nil
}

func (engine *Engine) Close(ctx context.Context) error {
	engine.mu.Lock()
	if !engine.closing {
		engine.closing = true
		active := make([]managedTask, 0, len(engine.tasks))
		for _, entry := range engine.tasks {
			active = append(active, entry.task)
		}
		go engine.shutdown(active)
	}
	engine.mu.Unlock()
	select {
	case <-engine.closed:
		return engine.shutdownError()
	default:
	}
	select {
	case <-engine.closed:
		return engine.shutdownError()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (engine *Engine) shutdown(active []managedTask) {
	for _, current := range active {
		current.Stop(task.ApplicationClosed)
	}
	for _, current := range active {
		<-current.Done()
	}
	engine.network.Close()
	engine.networkState.Close()
	capacityErr := wrapStructuralShutdownError(engine.revisions.Close())
	receiveCapacityErr := wrapStructuralShutdownError(engine.receiveCapacity.Close())
	var retainedErr error
	catalogUsage, cacheBytes := engine.catalog.Snapshot().Used, engine.cache.Used()
	cacheErr := engine.cache.Close()
	if catalogUsage != (catalog.ResourceUsage{}) || cacheErr != nil {
		retainedErr = &UnreleasedResourcesError{CatalogUsage: catalogUsage, CacheBytes: cacheBytes, cause: cacheErr}
	}
	engine.mu.Lock()
	taskCleanupErrors := uint64(len(engine.cleanupErrors))
	// Order engine-level structural shutdown failures ahead of task-scoped
	// cleanup errors so raw close output leads with process invariant leaks.
	closeErrors := make([]error, 0, 3+len(engine.cleanupErrors))
	closeErrors = append(closeErrors, capacityErr, receiveCapacityErr, retainedErr)
	closeErrors = append(closeErrors, engine.cleanupErrors...)
	engine.closeErr = errors.Join(closeErrors...)
	engine.cleanupErrors = nil
	closeErr := engine.closeErr
	engine.mu.Unlock()
	if closeErr != nil && engine.diagnostics.Enabled() {
		// Emit privacy-safe shutdown accounting before closing engine.closed so
		// hosts that seal diagnostics after Engine.Close still retain why close failed.
		engine.diagnostics.Record(engineShutdownFailure{
			taskCleanupErrors:     taskCleanupErrors,
			revisionCapacityError: capacityErr != nil,
			receiveCapacityError:  receiveCapacityErr != nil,
			retainedCatalog:       catalogUsage,
			retainedCacheBytes:    cacheBytes,
		})
	}
	close(engine.closed)
}

type engineShutdownFailure struct {
	taskCleanupErrors     uint64
	revisionCapacityError bool
	receiveCapacityError  bool
	retainedCatalog       catalog.ResourceUsage
	retainedCacheBytes    uint64
}

func (f engineShutdownFailure) DiagnosticRecord() diagnostics.Record {
	fields := diagnostics.Fields{
		"task_cleanup_errors":      diagnostics.Uint(f.taskCleanupErrors),
		"revision_capacity_failed": diagnostics.Bool(f.revisionCapacityError),
		"receive_capacity_failed":  diagnostics.Bool(f.receiveCapacityError),
		"retained_cache_bytes":     diagnostics.Uint(f.retainedCacheBytes),
	}
	if f.retainedCatalog != (catalog.ResourceUsage{}) {
		fields["retained_catalog"] = diagnostics.Object(diagnostics.Fields{
			"active_scans": diagnostics.Uint(f.retainedCatalog.ActiveScans),
			"scan_work":    diagnostics.Uint(f.retainedCatalog.ScanWork),
			"entries":      diagnostics.Uint(f.retainedCatalog.Entries),
			"memory_bytes": diagnostics.Uint(f.retainedCatalog.MemoryBytes),
		})
	}
	return diagnostics.New("engine_shutdown_failed", fields)
}

func (engine *Engine) shutdownError() error {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	return engine.closeErr
}

type lockedReader struct {
	mu     sync.Mutex
	reader io.Reader
}

func (reader *lockedReader) Read(buffer []byte) (int, error) {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	return reader.reader.Read(buffer)
}
