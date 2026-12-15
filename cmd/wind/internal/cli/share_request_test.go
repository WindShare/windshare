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

func TestGroupedChildCountUsesDistinctDirectSelections(t *testing.T) {
	for _, test := range []struct {
		paths []string
		want  int
	}{
		{[]string{"proj", "proj/README.md", "other"}, 0},
		{[]string{"proj", "proj/a", "./proj/a"}, 0},
		{[]string{"proj", "proj/a", "proj/sub/b"}, 0},
		{[]string{"proj", "project/a", "project/b"}, 0},
		{[]string{".", "..", "file"}, 0},
		{[]string{".", "a", "b"}, 2},
		{[]string{"proj/a", "proj/", "./proj/b", "proj/a", "other"}, 2},
		{[]string{"one", "one/a", "one/b", "two/c", "two/d", "two"}, 4},
	} {
		request := shareRequest{paths: test.paths}
		if got := request.groupedChildCount(); got != test.want {
			t.Errorf("grouped children in %q = %d, want %d", test.paths, got, test.want)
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
