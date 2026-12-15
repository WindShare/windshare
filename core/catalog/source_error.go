package catalog

import (
	"errors"
	"fmt"
	"strings"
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

// MaxSelectionOverlapSamples bounds the nested labels an overlap carries for
// display; NestedCount keeps the full count.
const MaxSelectionOverlapSamples = 3

// SelectionOverlapError identifies selections that another selected directory
// already includes, or one filesystem object selected through two paths.
// Sharing both would deliver the same content under two receiver paths.
// Labels are display facts.
type SelectionOverlapError struct {
	// ContainerLabel is the selected directory that includes the nested
	// selections. With Same it is the earlier of the two selections.
	ContainerLabel string
	// NestedLabels holds up to MaxSelectionOverlapSamples nested selections
	// in selection order. With Same it holds the later selection.
	NestedLabels []string
	// NestedCount counts every nested selection, including unlisted ones.
	NestedCount int
	// Same reports that both labels reach one object rather than one being
	// inside the other.
	Same bool
}

func (err *SelectionOverlapError) Error() string {
	nested := strings.Join(err.NestedLabels, ", ")
	if err.Same {
		return fmt.Sprintf("selected sources %q and %q are the same item", err.ContainerLabel, nested)
	}
	return fmt.Sprintf("%d selected sources (%s) are inside selected directory %q", err.NestedCount, nested, err.ContainerLabel)
}
