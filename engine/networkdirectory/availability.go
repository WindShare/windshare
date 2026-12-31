package networkdirectory

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/windshare/windshare/core/nodedirectory"
)

var ErrUnavailable = errors.New("built-in network unavailable")

type BlockingReason string

const (
	Unprovisioned        BlockingReason = "unprovisioned"
	InvalidConfiguration BlockingReason = "invalid_network_configuration"
	TrustStateUnreadable BlockingReason = "trust_state_unreadable"
	TrustStateInvalid    BlockingReason = "trust_state_invalid"
	TrustStateUnwritable BlockingReason = "trust_state_unwritable"
	SnapshotUnavailable  BlockingReason = "directory_unavailable"
	RefreshFailed        BlockingReason = "directory_refresh_failed"
)

// UnavailableError carries the owner's recovery decision, independently of the
// diagnostic cause. RetryAt is the earliest permitted refresh, not a promise of
// connectivity or an instruction for applications to start another poller.
type UnavailableError struct {
	Reason  BlockingReason
	RetryAt time.Time
	Cause   error
}

func (err *UnavailableError) Error() string {
	if err.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", ErrUnavailable, err.Reason, err.Cause)
	}
	return fmt.Sprintf("%s: %s", ErrUnavailable, err.Reason)
}
func (err *UnavailableError) Unwrap() error        { return err.Cause }
func (err *UnavailableError) Is(target error) bool { return target == ErrUnavailable }

// MirrorFailures excludes the directory's expiry sentinel from the individual
// attempts. A local trust failure must never be attributed to a mirror.
func (err *UnavailableError) MirrorFailures() []error {
	if err == nil || (err.Reason != SnapshotUnavailable && err.Reason != RefreshFailed) {
		return nil
	}
	attempts, _ := errors.AsType[MirrorFailures](err.Cause)
	return slices.Clone(attempts)
}

func blocked(reason BlockingReason, cause error) *UnavailableError {
	if previous, ok := errors.AsType[*UnavailableError](cause); ok {
		return previous
	}
	return &UnavailableError{Reason: reason, Cause: cause}
}

// Unavailability ignores maintenance failures while a trusted snapshot is usable.
func (directory *Directory) Unavailability() *UnavailableError {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	now := directory.config.Now()
	if directory.current.Usable(now, nodedirectory.DefaultGrace) {
		return nil
	}
	if !directory.hasRefreshSource() {
		return blocked(Unprovisioned, nil)
	}
	return directory.unavailableLocked(now)
}

func (directory *Directory) unavailableLocked(now time.Time) *UnavailableError {
	failure := *blocked(SnapshotUnavailable, directory.lastError)
	failure.RetryAt = directory.retryAtLocked(now)
	return &failure
}

func (directory *Directory) retryAtLocked(now time.Time) time.Time {
	// Explicit retry cooldown is tracked independently of background failure
	// streaks so modes without active background polling still throttle repeats.
	if now.Before(directory.explicitRetryAt) {
		return directory.explicitRetryAt
	}
	return time.Time{}
}

// RetryAt exposes only active explicit failure cooldown. Periodic schedules and
// longer background backoff must not postpone an explicit retry or alias refresh.
func (directory *Directory) RetryAt() time.Time {
	directory.mu.Lock()
	defer directory.mu.Unlock()
	return directory.retryAtLocked(directory.config.Now())
}
