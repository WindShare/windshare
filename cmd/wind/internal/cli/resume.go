package cli

import (
	"context"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/resumecommand"
	"github.com/windshare/windshare/core/diagnostics"
)

func (a *App) runResume(ctx context.Context, args []string) int {
	return a.resumeCommand().Execute(ctx, args).Int()
}

func (a *App) resumeCommand() command.Node {
	retry := command.Node{
		Name: "retry",
		Run: func(ctx context.Context, args []string) command.ExitCode {
			return command.ExitCode(a.runReceive(ctx, receiveResumeRetry, args))
		},
		Help: func() command.ExitCode {
			_, outcome := a.parseReceiveRequest(context.Background(), receiveResumeRetry, []string{"--help"})
			return command.ExitCode(outcome.exitCode())
		},
	}
	return resumecommand.Command(a.stderrLines(), a.executeResume, retry)
}

func (a *App) executeResume(ctx context.Context, request resumecommand.Request) (exit command.ExitCode) {
	closeApp, err := a.ensureApplication(diagnostics.Sink{})
	if err != nil {
		return command.ExitFailure
	}
	defer func() {
		code := exit.Int()
		a.closeCommandApplication(closeApp, &code)
		exit = command.ExitCode(code)
	}()
	runner := resumecommand.NewFilesystemRunner(resumecommand.FilesystemConfig{
		Recovery: a.application,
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
