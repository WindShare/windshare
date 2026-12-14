package resumecommand

import (
	"context"
	"errors"
	"fmt"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
)

const retryAction = "retry"

// HelpGroup builds the shared help router for "wind resume help [action]" and
// "wind help resume [action]". Callers that own "resume retry" (such as package
// cli) provide retryHelp so retry displays its own flag options; when nil,
// "retry" still resolves as a recognized action using the shared resume usage.
func HelpGroup(output command.LineOutput, retryHelp func() command.ExitCode) command.HelpGroup {
	logger := logFunc(func(format string, values ...any) {
		command.WriteLinef(output, format, values...)
	})
	return newHelpGroup(
		textRenderer{}.Usage,
		func(usage string) { command.WriteLines(output, usage) },
		logger,
		retryHelp,
	)
}

// Parse validates resume list/discard arguments before the caller acquires
// engine or destination authority. When ready is false, code is the terminal exit status.
func Parse(args []string, output command.LineOutput) (Request, command.ExitCode, bool) {
	logger := logFunc(func(format string, values ...any) {
		command.WriteLinef(output, format, values...)
	})
	return parseRequest(
		args,
		flagRequestParser{},
		textRenderer{}.Usage,
		func(usage string) { command.WriteLines(output, usage) },
		logger,
	)
}

// Runner owns argument handling, item numbering and terminal confirmation.
// Engine inventories retain the authority and all recovery decisions.
type Runner struct {
	dependencies resumeDependencies
}

func newRunner(dependencies resumeDependencies) Runner {
	return Runner{dependencies: dependencies}
}

func (runner Runner) Run(ctx context.Context, args []string) command.ExitCode {
	request, code, ready := parseRequest(
		args,
		runner.dependencies.parser,
		runner.dependencies.renderer.Usage,
		runner.dependencies.output.WriteUsage,
		runner.dependencies.logger,
	)
	if !ready {
		return code
	}
	return runner.Execute(ctx, request)
}

func (runner Runner) Execute(ctx context.Context, request Request) command.ExitCode {
	switch request.action {
	case "list":
		return runner.executeList(ctx, request.rootPath)
	case "discard":
		return runner.executeDiscard(ctx, request.rootPath, request.itemNumber)
	default:
		return command.ExitFailure
	}
}

func parseRequest(
	args []string,
	parser resumeRequestParser,
	usage func() string,
	writeUsage func(string),
	logger resumeLogger,
) (Request, command.ExitCode, bool) {
	if len(args) == 0 {
		logger.Logf("resume: exactly one action is required")
		writeUsage(usage())
		return Request{}, command.ExitUsage, false
	}
	if command.IsHelpFlag(args[0]) {
		writeUsage(usage())
		return Request{}, command.ExitOK, false
	}
	if args[0] == "help" {
		return Request{}, newHelpGroup(usage, writeUsage, logger, nil).Resolve(args[1:]), false
	}
	parseAction, ok := lookupAction(args[0])
	if !ok {
		logger.Logf("resume: unknown action %q", command.RedactCommandToken(args[0]))
		writeUsage(usage())
		return Request{}, command.ExitUsage, false
	}
	request, err := parseAction(args[1:], parser)
	if err != nil {
		return Request{}, unreadyRequest("resume "+args[0], err, usage, writeUsage, logger), false
	}
	return request, command.ExitOK, true
}

type actionParser func(rest []string, parser resumeRequestParser) (Request, error)

func lookupAction(action string) (actionParser, bool) {
	switch action {
	case "list":
		return func(rest []string, parser resumeRequestParser) (Request, error) {
			parsed, err := parser.ParseRoot("resume list", rest)
			if err != nil {
				return Request{}, err
			}
			return Request{action: "list", rootPath: parsed.rootPath}, nil
		}, true
	case "discard":
		return func(rest []string, parser resumeRequestParser) (Request, error) {
			parsed, err := parser.ParseDiscard(rest)
			if err != nil {
				return Request{}, err
			}
			return Request{action: "discard", rootPath: parsed.rootPath, itemNumber: parsed.itemNumber}, nil
		}, true
	default:
		return nil, false
	}
}

func newHelpGroup(
	usage func() string,
	writeUsage func(string),
	logger resumeLogger,
	retryHelp func() command.ExitCode,
) command.HelpGroup {
	return command.HelpGroup{
		Label:     "resume help",
		WriteSelf: func() { writeUsage(usage()) },
		Lookup: func(topic string) (command.HelpTarget, bool) {
			if topic == retryAction {
				return command.HelpLeaf(retryHelp), true
			}
			_, ok := lookupAction(topic)
			return command.HelpGroupUsage(), ok
		},
		Unknown: func(topic string) {
			logger.Logf("resume: unknown action %q", command.RedactCommandToken(topic))
			writeUsage(usage())
		},
		WriteError: func(message string) {
			logger.Logf("%s", message)
		},
	}
}

// unreadyRequest answers a request that cannot run. Help is answered before any
// inventory is opened, so it can never touch destination state even when it
// follows otherwise valid discard arguments.
func unreadyRequest(
	action string,
	err error,
	usage func() string,
	writeUsage func(string),
	logger resumeLogger,
) command.ExitCode {
	if errors.Is(err, command.ErrHelp) {
		writeUsage(usage())
		return command.ExitOK
	}
	logger.Logf("%s: %v", action, err)
	return command.ParseExitCode(err)
}

func (runner Runner) executeList(ctx context.Context, rootPath string) command.ExitCode {
	inventory, err := runner.dependencies.inventories.OpenResumeStateInventory(ctx, rootPath)
	if err != nil {
		return runner.reportListOpenFailure(err)
	}
	if inventory == nil {
		return runner.reportListOpenFailure(errResumeStateContract)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil {
		return runner.reportListOpenFailure(err)
	}
	rendered, needsAttention, err := runner.dependencies.renderer.Inventory(snapshot)
	if err != nil {
		runner.dependencies.logger.Logf("resume list: current inventory could not be represented safely")
		return command.ExitFailure
	}
	if err := runner.dependencies.output.WriteResult(rendered); err != nil {
		runner.dependencies.logger.Logf("resume list: result output failed")
		return command.ExitFailure
	}
	if needsAttention {
		runner.dependencies.logger.Logf("resume list: destination state needs attention; no objects were changed")
		return command.ExitFailure
	}
	return command.ExitOK
}

func recoveryFailure(err error) *engine.RecoveryFailure {
	if failure, ok := errors.AsType[*engine.RecoveryFailure](err); ok {
		return failure
	}
	return engine.RecoveryDestinationFailure(err)
}

func failureStatus(failure *engine.RecoveryFailure, attentionStatus string) string {
	switch failure.Kind {
	case engine.RecoveryFailureBusy:
		return resumeBusyStatus
	case engine.RecoveryFailureChanged:
		return resumeDiscardStatusChanged
	case engine.RecoveryFailureCancelled:
		return resumeCancelledStatus
	default:
		return attentionStatus
	}
}

func (runner Runner) reportListOpenFailure(err error) command.ExitCode {
	failure := recoveryFailure(err)
	rendered, renderErr := runner.dependencies.renderer.ListControlStatus(
		failureStatus(failure, resumeListStatusNeedsAttention), failure.Reason, presentFailureDetail(failure),
	)
	if renderErr != nil {
		runner.dependencies.logger.Logf("resume list: status could not be represented safely")
	} else if writeErr := runner.dependencies.output.WriteResult(rendered); writeErr != nil {
		runner.dependencies.logger.Logf("resume list: status output failed")
	}
	message := "destination state could not be verified; no objects were changed"
	switch failure.Kind {
	case engine.RecoveryFailureCancelled:
		message = "command was cancelled; no additional objects were changed"
	case engine.RecoveryFailureBusy:
		message = "destination resume authority is already in use"
	default:
		if binding := destinationBindingResumeMessage(failure.Detail); binding != "" {
			message = binding
		}
	}
	runner.dependencies.logger.Logf("resume list: %s", message)
	return command.ExitFailure
}

func (runner Runner) executeDiscard(ctx context.Context, rootPath string, itemNumber int) command.ExitCode {
	inventory, err := runner.dependencies.inventories.OpenResumeStateInventory(ctx, rootPath)
	if err != nil {
		return runner.reportDiscardOpenFailure(itemNumber, err)
	}
	if inventory == nil {
		return runner.reportDiscardOpenFailure(itemNumber, errResumeStateContract)
	}
	snapshot, err := inventory.Snapshot()
	if err != nil {
		return runner.reportDiscardOpenFailure(itemNumber, err)
	}
	if failure := inventory.DiscardRestriction(); failure != nil {
		return runner.reportDiscardFailure(itemNumber, failure)
	}
	index := itemNumber - 1
	if index < 0 || index >= len(snapshot.Operations) {
		runner.dependencies.logger.Logf(
			"resume discard: --item %d is outside the current inventory (operations=%d)",
			itemNumber,
			len(snapshot.Operations),
		)
		return command.ExitUsage
	}
	selected := snapshot.Operations[index]
	if failure := inventory.CheckDiscard(selected.ID); failure != nil {
		return runner.reportDiscardFailure(itemNumber, failure)
	}

	confirmation := runner.dependencies.confirmation
	if confirmation == nil || !confirmation.Interactive() {
		return runner.reportDiscardControl(
			resumeConfirmationStatus,
			itemNumber,
			resumeTerminalRequiredReason,
			"discard confirmation requires an interactive terminal; no objects were changed",
		)
	}
	expected := fmt.Sprintf("discard %d", itemNumber)
	prompt, err := runner.dependencies.renderer.DiscardPrompt(itemNumber, selected, expected)
	if err != nil {
		return runner.reportDiscardOpenFailure(itemNumber, err)
	}
	line, err := confirmation.ReadLine(ctx, prompt)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return runner.reportDiscardControl(
				resumeCancelledStatus,
				itemNumber,
				resumeCommandCancelledReason,
				"command was cancelled; no objects were changed",
			)
		}
		runner.dependencies.logger.Logf("resume discard: terminal confirmation could not be read; no objects were changed")
		return command.ExitFailure
	}
	if line != expected {
		return runner.reportDiscardControl(
			resumeNotConfirmedStatus,
			itemNumber,
			resumeConfirmationMismatchReason,
			"confirmation did not match exactly; no objects were changed",
		)
	}

	result := inventory.Discard(ctx, selected.ID)
	if result.Report.Valid() {
		return runner.reportDiscardSettlement(itemNumber, result)
	}
	if result.Failure == nil {
		return runner.reportDiscardOpenFailure(itemNumber, engine.ErrRecoveryContract)
	}
	return runner.reportDiscardFailure(itemNumber, result.Failure)
}

func (runner Runner) reportDiscardOpenFailure(itemNumber int, err error) command.ExitCode {
	return runner.reportDiscardFailure(itemNumber, recoveryFailure(err))
}

func (runner Runner) reportDiscardFailure(itemNumber int, failure *engine.RecoveryFailure) command.ExitCode {
	message := "selected operation could not be verified; final and foreign objects were preserved"
	switch failure.Reason {
	case resumeRegistryUnknownReason:
		message = "registry ownership is uncertain; no objects were changed"
	case resumeOperationRunningReason:
		message = "selected operation is already running; no objects were changed"
	case resumeDestinationBusyReason:
		message = "destination resume authority is already in use"
	case resumeOperationChangedReason:
		message = "selected operation changed after listing; no additional objects were changed"
	case resumeCommandCancelledReason:
		message = "command was cancelled; no additional objects were changed"
	default:
		if binding := destinationBindingResumeMessage(failure.Detail); binding != "" {
			message = binding
		} else if failure.Kind == engine.RecoveryFailureNeedsAttention && failure.Reason != resumeOperationUnknownReason {
			message = "destination state could not be verified; no objects were changed"
		}
	}
	return runner.reportDiscardControlWithDetail(
		failureStatus(failure, resumeDiscardStatusNeedsAttention),
		itemNumber, failure.Reason, message, presentFailureDetail(failure),
	)
}

func destinationBindingResumeMessage(detail engine.RecoveryFailureDetail) string {
	if detail.Stage != output.FailureDestinationBinding {
		return ""
	}
	switch detail.DestinationBinding {
	case output.DestinationBindingNotFound:
		return "output directory was not found; check -o; no objects were changed"
	case output.DestinationBindingNotADirectory:
		return "output destination is not a directory; check -o; no objects were changed"
	case output.DestinationBindingAccessDenied:
		return "output directory could not be opened: permission denied; check -o; no objects were changed"
	case output.DestinationBindingReadOnly:
		return "output directory is on a read-only filesystem; check -o; no objects were changed"
	case output.DestinationBindingUnsupportedFilesystem:
		return "output directory is on an unsupported filesystem; check -o; no objects were changed"
	case output.DestinationBindingNoSpace:
		return "output directory has no space left on the device; no objects were changed"
	case output.DestinationBindingInUse:
		return "output directory is in use by another program; no objects were changed"
	case output.DestinationBindingIO:
		return "output directory could not be read (I/O error); no objects were changed"
	default:
		return ""
	}
}

func (runner Runner) reportDiscardControl(
	status string,
	itemNumber int,
	reason string,
	message string,
) command.ExitCode {
	return runner.reportDiscardControlWithDetail(
		status, itemNumber, reason, message, resumeFailureDetail{},
	)
}

func (runner Runner) reportDiscardControlWithDetail(
	status string,
	itemNumber int,
	reason string,
	message string,
	detail resumeFailureDetail,
) command.ExitCode {
	rendered, renderErr := runner.dependencies.renderer.DiscardControlStatus(
		status, itemNumber, reason, detail,
	)
	if renderErr != nil {
		runner.dependencies.logger.Logf("resume discard: status could not be represented safely")
	} else if err := runner.dependencies.output.WriteResult(rendered); err != nil {
		runner.dependencies.logger.Logf("resume discard: status output failed")
	}
	runner.dependencies.logger.Logf("resume discard: %s", message)
	return command.ExitFailure
}

func (runner Runner) reportDiscardSettlement(
	itemNumber int,
	result engine.RecoveryDiscardResult,
) command.ExitCode {
	rendered, err := runner.dependencies.renderer.DiscardReport(itemNumber, result.Report)
	if err != nil {
		runner.dependencies.logger.Logf("resume discard: settlement could not be represented safely")
		return command.ExitFailure
	}
	if err := runner.dependencies.output.WriteResult(rendered); err != nil {
		runner.dependencies.logger.Logf("resume discard: result output failed")
		return command.ExitFailure
	}
	if result.Successful() {
		return command.ExitOK
	}
	switch result.Report.Status {
	case resumeDiscardStatusDiscarded:
		runner.dependencies.logger.Logf(
			"resume discard: owned state was discarded, but destination authority did not close cleanly",
		)
	case resumeDiscardStatusCleanupPending:
		runner.dependencies.logger.Logf(
			"resume discard: owned cleanup is incomplete; final and foreign objects were preserved",
		)
	default:
		runner.dependencies.logger.Logf(
			"resume discard: operation needs attention; final and foreign objects were preserved",
		)
	}
	return command.ExitFailure
}
