package output

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"

	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

const (
	// ControlDirName keeps transfer state outside the public result tree.
	ControlDirName   = ".windshare-tmp"
	taskLockFileName = "task.lock"
	journalFileName  = "state.log"
	authorityIDFile  = "authority.id"

	privateDirMode  = fs.FileMode(0o700)
	publicDirMode   = fs.FileMode(0o755)
	privateFileMode = fs.FileMode(0o600)
	publicFileMode  = fs.FileMode(0o644)
)

func destinationBindingID(path string) [32]byte {
	return sha256.Sum256([]byte("windshare/destination-binding/v1\x00" + path))
}

func (a *Authority) certifyDir(
	ctx context.Context,
	dir *containerfs.Dir,
) (containerfs.Capabilities, destinationBindingStep, error) {
	probe := containerfs.ProbeDestination
	if a != nil && a.probeDest != nil {
		probe = a.probeDest
	}
	caps, err := probe(dir)
	if err != nil {
		return containerfs.Capabilities{}, bindingStepProbeDestination,
			wrapOutputFault(ctx, transferfault.OutputOwnership, "probe destination capabilities", err)
	}
	if err := caps.ValidateSupport(); err != nil {
		return containerfs.Capabilities{}, bindingStepValidateSupport,
			wrapOutputFault(ctx, transferfault.OutputUnsupportedFilesystem, "destination lacks required primitives", err)
	}
	return caps, bindingStepValidateSupport, nil
}

func (a *Authority) failOpenContainerLocked(ctx context.Context, err error) error {
	return a.failDestinationBindingLocked(
		bindingStepOpenContainer,
		wrapOutputFault(ctx, transferfault.OutputOwnership, "open destination container", err),
		nil,
	)
}

func (a *Authority) failDestinationBindingLocked(step destinationBindingStep, cause, cleanup error) error {
	return a.failDestinationBinding(step, cause, cleanup, a.bindingID)
}

func (a *Authority) failDestinationBinding(
	step destinationBindingStep,
	cause, cleanup error,
	bindingID [32]byte,
) error {
	primary := diagnoseDestinationBindingFailure(step, cause)
	if a != nil && !errors.Is(primary, context.Canceled) && !errors.Is(primary, context.DeadlineExceeded) {
		if diag, ok := DiagnosticFor(primary); ok && diag.Stage == FailureDestinationBinding {
			emitTrace(a.diagnostics, traceEvent{
				component:                "session",
				operation:                "admit_destination",
				decision:                 "rejected",
				failed:                   true,
				failureStage:             diag.Stage,
				destinationBindingReason: diag.DestinationBinding,
				nativeClass:              diag.NativeErrorClass,
				bindingID:                bindingID,
			})
		}
	}
	return freezeFailure(primary, cleanup)
}

func (a *Authority) bindOpenedRootLocked(
	ctx context.Context,
	root *containerfs.Dir,
	decision string,
	rollbackCreated []string,
) error {
	caps, step, err := a.certifyDir(ctx, root)
	if err != nil {
		closeErr := root.Close()
		containerfs.RemoveEmptyCreatedDirs(rollbackCreated)
		return a.failDestinationBindingLocked(step, err, closeErr)
	}
	bindingID := destinationBindingID(root.Path())
	a.pending = nil
	a.root = root
	a.caps = caps
	a.bindingID = bindingID
	emitTrace(a.diagnostics, traceEvent{
		component:    "session",
		operation:    "admit_destination",
		decision:     decision,
		bindingID:    bindingID,
		capabilities: caps,
	})
	return nil
}

// tryBindExistingRootLocked binds an existing destination directory that
// appeared after PrepareDestination preflighted a missing path (for example,
// created by a concurrent get targeting the same -o path).
func (a *Authority) tryBindExistingRootLocked(ctx context.Context) (bool, error) {
	if a.pending == nil {
		return a.root != nil, nil
	}
	root, exists, err := a.pending.ProbeExisting()
	if err != nil {
		return false, a.failOpenContainerLocked(ctx, err)
	}
	if !exists {
		return false, nil
	}
	if err := a.bindOpenedRootLocked(ctx, root, "admitted", nil); err != nil {
		return false, err
	}
	return true, nil
}

// materializeRootLocked creates (or opens, if a concurrent run already created
// it) and certifies a preflighted destination container immediately before the
// first operation state is written into it.
func (a *Authority) materializeRootLocked(ctx context.Context) error {
	if a.root != nil {
		return nil
	}
	if !a.createRoot || a.pending == nil {
		return transfer.ErrInvalidOutputBinding
	}
	root, created, err := a.pending.Materialize()
	if err != nil {
		return a.failOpenContainerLocked(ctx, err)
	}
	decision := "admitted"
	if len(created) > 0 {
		decision = "materialized"
	}
	return a.bindOpenedRootLocked(ctx, root, decision, created)
}
