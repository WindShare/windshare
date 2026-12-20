package resumecommand

import (
	"context"
	"io"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine/recovery"
)

// FilesystemConfig keeps raw terminal detection separate from diagnostic records;
// the CLI's stderr lock must not hide the underlying terminal file descriptor.
type FilesystemConfig struct {
	Input             io.Reader
	Output            io.Writer
	RawTerminalOutput io.Writer
	DiagnosticOutput  command.LineOutput
	Logf              func(string, ...any)
}

func NewFilesystemRunner(config FilesystemConfig) Runner {
	logger := logFunc(config.Logf)
	return newRunner(resumeDependencies{
		inventories: filesystemResumeStateInventoryOpener{},
		confirmation: newStdioResumeConfirmationTerminal(
			config.Input, config.RawTerminalOutput, config.DiagnosticOutput,
		),
		parser:   flagRequestParser{},
		renderer: textRenderer{},
		output:   streamResumeOutput{result: config.Output, usage: config.DiagnosticOutput},
		logger:   logger,
	})
}

type filesystemResumeStateInventoryOpener struct{}

func (filesystemResumeStateInventoryOpener) OpenResumeStateInventory(
	ctx context.Context,
	rootPath string,
) (resumeStateInventory, error) {
	return recovery.Inspect(ctx, filesystem.Recovery(filesystem.RecoveryConfig{RootPath: rootPath}))
}
