package cli

import (
	"context"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/resumecommand"
)

func (a *App) runResume(ctx context.Context, args []string) int {
	return a.resumeCommand().Execute(ctx, args).Int()
}

func (a *App) resumeCommand() command.Node {
	retry := command.Leaf(command.LeafSpec{
		Name: "retry",
		Run: func(ctx context.Context, args []string) command.ExitCode {
			return command.ExitCode(a.runReceive(ctx, receiveResumeRetry, args))
		},
		Help: func() { a.writeReceiveHelp(receiveResumeRetry) },
	})
	return resumecommand.Command(a.stderrLines(), a.executeResume, retry)
}

func (a *App) executeResume(ctx context.Context, request resumecommand.Request) command.ExitCode {
	// Standalone resume list/discard inspects only destination state without
	// constructing a transfer Engine, built-in network runtime, or OS watcher.
	recovery := resumecommand.LocalRecovery()
	if a.application != nil {
		recovery = resumecommand.EngineRecovery(a.application)
	}
	runner := resumecommand.NewFilesystemRunner(resumecommand.FilesystemConfig{
		Recovery: recovery,
		Input:    a.Stdin,
		Output:   a.Stdout,
		// Resume still needs the raw descriptor for interactivity detection, but
		// every byte of human output is coordinated by TerminalCanvas.
		RawTerminalOutput: a.Stderr,
		DiagnosticOutput:  a.stderrLines(),
		Logf:              a.writeCompleteLine,
	})
	return runner.Execute(ctx, request)
}
