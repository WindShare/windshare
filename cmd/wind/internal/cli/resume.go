package cli

import (
	"context"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/resumecommand"
	"github.com/windshare/windshare/core/diagnostics"
)

func (a *App) runResume(ctx context.Context, args []string) (code int) {
	if len(args) > 0 && args[0] == "retry" {
		return a.runReceive(ctx, receiveResumeRetry, args[1:])
	}
	if len(args) > 0 && args[0] == "help" {
		return a.runResumeHelp(ctx, args[1:])
	}
	request, exit, ready := resumecommand.Parse(args, a.stderrLines())
	if !ready {
		return exit.Int()
	}
	closeApp, err := a.ensureApplication(diagnostics.Sink{})
	if err != nil {
		return ExitFailure
	}
	defer a.closeCommandApplication(closeApp, &code)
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
	return runner.Execute(ctx, request).Int()
}

func (a *App) runResumeHelp(ctx context.Context, args []string) int {
	req, err := command.ParseHelpRequest("resume help", args)
	if err != nil {
		a.writeCompleteLine("resume help: %v", err)
		return command.ParseExitCode(err).Int()
	}
	if req.Kind == command.HelpTopicSelf {
		_, exit, _ := resumecommand.Parse([]string{"--help"}, a.stderrLines())
		return exit.Int()
	}
	if req.Topic == "retry" {
		if len(req.Rest) > 0 {
			a.writeCompleteLine("resume help: resume retry has no subcommands")
			return ExitUsage
		}
		return a.runReceive(ctx, receiveResumeRetry, []string{"--help"})
	}
	_, exit, _ := resumecommand.Parse(command.ForwardHelpArgs(req.Topic, req.Rest...), a.stderrLines())
	return exit.Int()
}
