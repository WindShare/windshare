package cli

import (
	"bufio"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
)

// retainedProgressFixture mirrors a second Ctrl-C pause: one small file was
// delivered by an earlier run and a large file keeps a 16.0 MiB partial.
func retainedProgressFixture() transfer.JobResult {
	return transfer.JobResult{Progress: transfer.ReceiveProgressSnapshot{
		Discovery:                transfer.DiscoveryComplete,
		RestartReusableBytes:     16_777_216,
		PreviouslyPublishedBytes: 2,
		FileOutcomes:             transfer.FileOutcomeSummary{PreviouslyPublishedFiles: 1},
		CountersExact:            true,
	}}
}

// firstPauseProgressFixture mirrors an initial pause before any earlier run
// delivered files.
func firstPauseProgressFixture() transfer.JobResult {
	return transfer.JobResult{Progress: transfer.ReceiveProgressSnapshot{
		Discovery:            transfer.DiscoveryComplete,
		RestartReusableBytes: 16_777_216,
		CountersExact:        true,
	}}
}

func TestReceiveRecoveryReportsRetainedProgressInSummaryUnits(t *testing.T) {
	t.Run("second pause includes previously delivered files", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		app.reportReceiveRecovery(engine.ReceiveResult{
			Transfer: retainedProgressFixture(),
			Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
		}, receiveReportContext{outputDirectory: "out"})
		assertContainsAndExcludes(t, stderr.String(),
			[]string{"Saved partials: 16.0 MiB. Previously delivered: 1 file (2 B)."},
			[]string{"16777216", "1 files", "bytes"})
	})

	t.Run("first pause omits zero previously delivered clause", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		app.reportReceiveRecovery(engine.ReceiveResult{
			Transfer: firstPauseProgressFixture(),
			Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
		}, receiveReportContext{outputDirectory: "out"})
		assertContainsAndExcludes(t, stderr.String(),
			[]string{"Saved partials: 16.0 MiB."},
			[]string{"Previously delivered", "16777216", "bytes"})
	})

	t.Run("retry preparation failure without transfer snapshot omits fake zero counts", func(t *testing.T) {
		operation, _ := newGetReportingIDs(t)
		app, stderr := newSourceDriftReportingApp(t)
		app.reportReceiveRecovery(engine.ReceiveResult{
			Operation: operation,
			Recovery:  engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
		}, receiveReportContext{outputDirectory: "out"})
		assertContainsAndExcludes(t, stderr.String(),
			[]string{"wind resume retry"},
			[]string{"Saved partials", "Previously delivered", ">="})
	})
}

func TestReceivePausePromptReportsRetainedProgressInSummaryUnits(t *testing.T) {
	t.Run("second pause includes previously delivered files", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		pause := engine.ReceivePause{
			Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
			Failure:  engine.Failure{Code: engine.FailureDeadline},
			Actions:  []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
			Transfer: retainedProgressFixture(),
		}
		if _, err := app.promptReceiveRecovery(t.Context(), bufio.NewReader(strings.NewReader("e\n")), pause); err != nil {
			t.Fatal(err)
		}
		assertContainsAndExcludes(t, stderr.String(),
			[]string{"Download paused: The operation timed out. Saved partials: 16.0 MiB. Previously delivered: 1 file (2 B)."},
			[]string{"16777216", "1 files", "bytes"})
	})

	t.Run("first pause omits zero previously delivered clause", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		pause := engine.ReceivePause{
			Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
			Failure:  engine.Failure{Code: engine.FailureDeadline},
			Actions:  []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
			Transfer: firstPauseProgressFixture(),
		}
		if _, err := app.promptReceiveRecovery(t.Context(), bufio.NewReader(strings.NewReader("e\n")), pause); err != nil {
			t.Fatal(err)
		}
		assertContainsAndExcludes(t, stderr.String(),
			[]string{"Download paused: The operation timed out. Saved partials: 16.0 MiB."},
			[]string{"Previously delivered", "16777216", "bytes"})
	})

	t.Run("retry preparation failure without transfer snapshot omits fake zero counts", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		pause := engine.ReceivePause{
			Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
			Failure:  engine.Failure{Code: engine.FailureRelayUnavailable},
			Actions:  []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
		}
		if _, err := app.promptReceiveRecovery(t.Context(), bufio.NewReader(strings.NewReader("e\n")), pause); err != nil {
			t.Fatal(err)
		}
		assertContainsAndExcludes(t, stderr.String(),
			[]string{"Download paused: The relay is unavailable."},
			[]string{"Saved partials", "Previously delivered", ">=", ".."})
	})
}
