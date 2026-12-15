package catalog

import (
	"errors"
	"fmt"
)

// SourceFailure distinguishes adapter failures without requiring native error
// types or leaking the provider's lookup interpretation into its consumers.
type SourceFailure uint8

const (
	SourceFailureUnavailable SourceFailure = iota + 1
	SourceFailureMissing
	SourceFailureAccessDenied
	SourceFailureUnsupported
	SourceFailureCloudPlaceholder
	SourceFailureStale
)

type SourceError struct {
	Operation string
	Reference SourceReference
	Failure   SourceFailure
	Cause     error
}

func (err *SourceError) Error() string {
	return fmt.Sprintf("file source %s: %v", err.Operation, err.Cause)
}

func (err *SourceError) Unwrap() error { return err.Cause }

// ErrFilesystemRootSelection marks a selected path that resolves to a
// filesystem root, which has no leaf component name to mount under the
// synthetic share root.
var ErrFilesystemRootSelection = errors.New("filesystem root cannot be shared directly")

// SelectionError identifies the caller's selected item when acquisition fails.
// Label is display-only: providers retain all authority to resolve the selection.
type SelectionError struct {
	Label string
	Cause error
}

func (err *SelectionError) Error() string {
	return fmt.Sprintf("select source %q: %v", err.Label, err.Cause)
}
func (err *SelectionError) Unwrap() error { return err.Cause }

// SelectionNameCollisionError identifies selections that cannot coexist under
// the synthetic root. Labels are display facts, not filesystem authority; this
// error is distinct from catalog integrity failures such as duplicate node IDs.
type SelectionNameCollisionError struct {
	FirstLabel  string
	SecondLabel string
}

func (err *SelectionNameCollisionError) Error() string {
	return fmt.Sprintf("selected sources %q and %q have colliding names", err.FirstLabel, err.SecondLabel)
}

// SelectionOverlapError identifies a selection that the share would already
// deliver through another selected directory, or the same filesystem object
// selected through two different paths. Sharing both would send the same
// content twice under different receiver paths. Labels are display facts.
type SelectionOverlapError struct {
	ContainerLabel string
	NestedLabel    string
	// Same reports that both labels reach one object rather than one being
	// inside the other.
	Same bool
}

func (err *SelectionOverlapError) Error() string {
	if err.Same {
		return fmt.Sprintf("selected sources %q and %q are the same item", err.ContainerLabel, err.NestedLabel)
	}
	return fmt.Sprintf("selected source %q is inside selected directory %q", err.NestedLabel, err.ContainerLabel)
}
