package cli

import (
	"io"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/internal/diaglog"
)

func TestShareRequestOwnsVerboseAndTraceOptionsAcrossInterleavedArguments(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "share.ndjson")
	app := &App{Stderr: io.Discard}
	t.Cleanup(app.closeTerminalOutput)
	request, parse := app.parseShareRequest([]string{
		"selected-one", "-v", "selected-two", "--trace", tracePath,
		"--front-url", "https://front.example", "--relay", "https://relay.example",
	})
	target, targetErr := request.observation.traceTarget()
	expected, _ := diaglog.ExactFile(tracePath)
	if parse != requestParseReady || !request.observation.verbose || targetErr != nil || target != expected ||
		len(request.paths) != 2 || request.paths[0] != "selected-one" || request.paths[1] != "selected-two" {
		t.Fatalf("share request = %#v, parse = %d", request, parse)
	}
}

func TestShareIdleTimeoutValidationFollowsRelayIntent(t *testing.T) {
	app := &App{Stderr: io.Discard}
	t.Cleanup(app.closeTerminalOutput)
	for _, tc := range []struct {
		value    string
		explicit bool
		want     requestParseOutcome
	}{
		{"0", false, requestParseUsageFailure}, {"0", true, requestParseReady},
		{"-1h", true, requestParseUsageFailure}, {"24", false, requestParseUsageFailure},
		{"72h", false, requestParseReady}, {"73h", false, requestParseUsageFailure},
		{"96h", true, requestParseReady}, {"30m", false, requestParseReady},
	} {
		args := []string{"selected", "--idle-timeout=" + tc.value}
		if tc.explicit {
			args = append(args, "--relay", "https://relay.example")
		}
		if _, got := app.parseShareRequest(args); got != tc.want {
			t.Errorf("%v = %v, want %v", args, got, tc.want)
		}
	}
}

func TestShareRequestRejectsTraceOnCapabilityStream(t *testing.T) {
	app := &App{Stderr: io.Discard}
	t.Cleanup(app.closeTerminalOutput)
	if _, parse := app.parseShareRequest([]string{"selected", "--trace=-"}); parse != requestParseUsageFailure {
		t.Fatalf("trace stdout parse = %d, want %d", parse, requestParseUsageFailure)
	}
	if _, parse := app.parseShareRequest([]string{"selected", "--trace-dir=-"}); parse != requestParseUsageFailure {
		t.Fatalf("trace directory stdout parse = %d, want %d", parse, requestParseUsageFailure)
	}
	if _, parse := app.parseShareRequest([]string{
		"selected", "--trace", "one.ndjson", "--trace-dir", "traces",
	}); parse != requestParseUsageFailure {
		t.Fatalf("conflicting target parse = %d, want %d", parse, requestParseUsageFailure)
	}
}
