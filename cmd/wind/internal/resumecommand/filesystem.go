package resumecommand

import (
	"context"
	"io"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
)

type engineRecoveryInspector interface {
	InspectRecovery(context.Context, engine.RecoveryAuthority) (*engine.RecoveryInventory, error)
}

// RecoveryOpener opens a recovery inventory for a destination authority.
type RecoveryOpener interface {
	open(context.Context, engine.RecoveryAuthority) (resumeStateInventory, error)
}

type localRecoveryOpener struct{}

func (localRecoveryOpener) open(ctx context.Context, authority engine.RecoveryAuthority) (resumeStateInventory, error) {
	return recovery.Inspect(ctx, authority)
}

// LocalRecovery inspects destinations directly via engine/recovery without
// constructing a transfer Engine, network runtime, or OS network watcher.
func LocalRecovery() RecoveryOpener {
	return localRecoveryOpener{}
}

type engineRecoveryOpener struct {
	inspector engineRecoveryInspector
}

func (opener engineRecoveryOpener) open(ctx context.Context, authority engine.RecoveryAuthority) (resumeStateInventory, error) {
	if opener.inspector == nil {
		return nil, engine.RecoveryDestinationFailure(engine.ErrRecoveryContract)
	}
	return opener.inspector.InspectRecovery(ctx, authority)
}

// EngineRecovery delegates destination inspection to an existing Engine.
func EngineRecovery(inspector engineRecoveryInspector) RecoveryOpener {
	if inspector == nil {
		return nil
	}
	return engineRecoveryOpener{inspector: inspector}
}

// FilesystemConfig keeps raw terminal detection separate from diagnostic records;
// the CLI's stderr lock must not hide the underlying terminal file descriptor.
type FilesystemConfig struct {
	Recovery          RecoveryOpener
	Input             io.Reader
	Output            io.Writer
	RawTerminalOutput io.Writer
	DiagnosticOutput  command.LineOutput
	Logf              func(string, ...any)
}

func NewFilesystemRunner(config FilesystemConfig) Runner {
	logger := logFunc(config.Logf)
	return newRunner(resumeDependencies{
		inventories: filesystemResumeStateInventoryOpener{recovery: config.Recovery},
		confirmation: newStdioResumeConfirmationTerminal(
			config.Input, config.RawTerminalOutput, config.DiagnosticOutput,
		),
		parser:   flagRequestParser{},
		renderer: textRenderer{},
		output:   streamResumeOutput{result: config.Output, usage: config.DiagnosticOutput},
		logger:   logger,
	})
}

type filesystemResumeStateInventoryOpener struct {
	recovery RecoveryOpener
}

func (opener filesystemResumeStateInventoryOpener) OpenResumeStateInventory(
	ctx context.Context,
	rootPath string,
) (resumeStateInventory, error) {
	if opener.recovery == nil {
		return nil, engine.RecoveryDestinationFailure(engine.ErrRecoveryContract)
	}
	return opener.recovery.open(ctx, filesystem.Recovery(filesystem.RecoveryConfig{RootPath: rootPath}))
}
