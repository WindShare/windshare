package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/internal/testoutputroot"
	"github.com/windshare/windshare/internal/testprocess"
	"github.com/windshare/windshare/internal/testrun"
)

const (
	v2FrontendBaseURL             = "https://front.example"
	v2ProcessTimeout              = 30 * time.Second
	v2DurableResumeProcessTimeout = 90 * time.Second
	v2OwnedProcessDeadline        = 5 * time.Minute
	v2ProcessTerminationGrace     = 10 * time.Second
)

const (
	v2ResumeFileCount        = 2
	v2ResumeFileBytes        = 8 << 20
	v2FailureLogStreamBytes  = 4 << 10
	v2OutputControlDirectory = ".windshare-tmp"
	// v2UsageExitCode is wind's exit status for a request the user must correct.
	v2UsageExitCode = 2
	// v2DefaultResultFolder names the result root of a synthetic selection.
	v2DefaultResultFolder = "windshare"

	v2PionRelayCutPayloadBytes  int64 = 1 << 20
	v2PionRelayCutBlockBytes          = 4 << 10
	v2PionRelayCutPayloadSHA256       = "fbbab289f7f94b25736c58be46a994c441fd02552cc6022352e3d86d2fab7c83"
	v2PionRelayCutTailName            = "z-after-cut.txt"
	v2PionRelayCutTailPayload         = "content requested after the relay cut\n"

	v2ShareCommandComponent      = "wind_share"
	v2GetCommandComponent        = "wind_get"
	v2ResumeListCommandComponent = "wind_resume_list"
)

const (
	v2ProgressiveCatalogScenario = "v2-progressive-catalog"
	v2PionRelayCutScenario       = "v2-pion-relay-cut"
	v2DurableResumeScenario      = "v2-durable-resume"
)

type processOutputView struct {
	snapshot func() testprocess.OutputSnapshot
}

func (view *processOutputView) String() string {
	if view == nil || view.snapshot == nil {
		return ""
	}
	return view.snapshot().String()
}

func (view *processOutputView) diagnosticString() string {
	value := view.String()
	if len(value) <= v2FailureLogStreamBytes {
		return value
	}
	// Keep both causal startup output and the terminal tail without letting a
	// many-file cascade turn one failed assertion into an unbounded CI log.
	edgeBytes := v2FailureLogStreamBytes / 2
	omitted := len(value) - 2*edgeBytes
	return fmt.Sprintf("%s\n... %d bytes omitted ...\n%s", value[:edgeBytes], omitted, value[len(value)-edgeBytes:])
}

type v2Process struct {
	scenario  *v2Scenario
	component string
	owner     *testprocess.Owner
	owned     *testprocess.Process
	stdout    *processOutputView
	stderr    *processOutputView
	done      chan struct{}
	result    testprocess.Result
	err       error
	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error

	milestones         *observationMilestones
	userTracePath      string
	userTraceCommand   string
	traceForbidden     []string
	stderrForbidden    []string
	userTraceValidated bool
}

func startV2Process(
	t *testing.T,
	scenario *v2Scenario,
	component string,
	binary string,
	arguments ...string,
) *v2Process {
	t.Helper()
	phaseContext := v2ProcessPhaseContext{Component: component}
	phase := scenario.startPhase(t, v2ProcessStartMilestone, phaseContext)
	// Child processes own their relay selection and must never inherit personal access keys.
	configPath := filepath.Join(t.TempDir(), "sharing.json")
	if err := os.WriteFile(configPath, []byte(`{"profiles":[],"active_relays":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	environment, err := testprocess.InheritEnvironment(map[string]string{"WINDSHARE_CONFIG_FILE": configPath})
	if err != nil {
		t.Fatalf("prepare %s child environment: %v", component, err)
	}
	binaries := loadE2EBinaries(t)
	owner, err := testprocess.NewOwner(binaries.processOwner)
	if err != nil {
		t.Fatalf("open external process owner for %s: %v", component, err)
	}
	process := &v2Process{
		scenario:  scenario,
		component: component,
		owner:     owner,
		done:      make(chan struct{}),
		closeDone: make(chan struct{}),
	}
	cleanupName := fmt.Sprintf("%s process tree", component)
	t.Cleanup(func() {
		if err := process.close(); err != nil {
			t.Errorf(
				"clean externally owned process tree: run_id=%s operation_id=%s scenario=%s component=%s cleanup=%v",
				scenario.operation.RunID(), scenario.operation.ID(), scenario.operation.Scenario(), component, err,
			)
		}
	})
	scenario.trace.RequireCleanup(t, cleanupName, process.closeWithContext)
	process.owned, err = owner.Start(t.Context(), testprocess.Spec{
		Identity: testrun.Identity{
			RunID:       scenario.operation.RunID(),
			OperationID: scenario.operation.ID(),
			Scenario:    scenario.operation.Scenario(),
		},
		Command: testprocess.Command{
			Executable: binary, Arguments: arguments, WorkingDirectory: repoRoot(), Environment: environment,
		},
		Deadline: v2OwnedProcessDeadline, TerminationGrace: v2ProcessTerminationGrace,
	})
	if err != nil {
		t.Fatalf("start externally owned %s (%s): %v", component, filepath.Base(binary), err)
	}
	process.stdout = &processOutputView{snapshot: process.owned.Stdout}
	process.stderr = &processOutputView{snapshot: process.owned.Stderr}
	go func() {
		process.result, process.err = process.owned.Wait(context.Background())
		close(process.done)
	}()
	scenario.succeedPhase(t, phase, phaseContext)
	return process
}

func startTracedV2Process(
	t *testing.T,
	scenario *v2Scenario,
	component string,
	binary string,
	arguments ...string,
) *v2Process {
	t.Helper()
	command := ""
	if len(arguments) > 0 {
		command = arguments[0]
	}
	if command != "share" && command != "get" {
		t.Fatalf("user trace requested for unsupported command %q", command)
	}
	tracePath := filepath.Join(t.TempDir(), component+"-user-trace.ndjson")
	if !filepath.IsAbs(tracePath) {
		t.Fatalf("user trace path is not absolute: %q", tracePath)
	}
	arguments = append(append([]string(nil), arguments...), "--trace", tracePath)
	process := startV2Process(t, scenario, component, binary, arguments...)
	process.userTracePath = tracePath
	process.userTraceCommand = command
	process.milestones = &observationMilestones{path: tracePath, command: command, done: process.done}
	t.Cleanup(process.milestones.close)
	t.Cleanup(func() { process.logFailureTrace(t) })
	return process
}

func requireV2ProcessScenario(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("real child processes and end-to-end transfer exceed the short-test budget")
	}
}

func (process *v2Process) close() error {
	if process == nil {
		return nil
	}
	closeContext, cancel := context.WithTimeout(context.Background(), v2ProcessTerminationGrace)
	defer cancel()
	return process.closeWithContext(closeContext)
}

func (process *v2Process) closeWithContext(closeContext context.Context) error {
	if process == nil {
		return nil
	}
	if closeContext == nil {
		return errors.New("close process context is nil")
	}
	process.closeOnce.Do(func() {
		go process.runClose(closeContext)
	})
	select {
	case <-process.closeDone:
		return process.closeErr
	case <-closeContext.Done():
		return closeContext.Err()
	}
}

func (process *v2Process) runClose(closeContext context.Context) {
	defer close(process.closeDone)
	var stopErr error
	var cleanupErr error
	if process.owned != nil {
		result, err := process.owned.Stop(closeContext)
		stopErr = err
		if result.ExitCode != nil {
			cleanupErr = testprocess.RequireClean(result, nil)
		}
	}
	var ownerErr error
	if process.owner != nil {
		ownerErr = process.owner.Close()
	}
	process.closeErr = errors.Join(stopErr, cleanupErr, ownerErr)
}

func (process *v2Process) stop(t *testing.T) {
	t.Helper()
	phaseContext := v2ProcessPhaseContext{Component: process.component}
	phase := process.scenario.startPhase(t, v2ProcessStopMilestone, phaseContext)
	if err := process.close(); err != nil {
		recordErr := phase.Fail(v2ActionFailureReason)
		t.Fatalf(
			"stop externally owned process tree: run_id=%s operation_id=%s scenario=%s component=%s cleanup=%v stdout=%q stderr=%q",
			process.scenario.operation.RunID(), process.scenario.operation.ID(), process.scenario.operation.Scenario(), process.component,
			errors.Join(err, recordErr), process.stdout.diagnosticString(), process.stderr.diagnosticString(),
		)
	}
	process.scenario.succeedPhase(t, phase, phaseContext)
}

func (process *v2Process) interrupt(t *testing.T) {
	t.Helper()
	phaseContext := v2ProcessPhaseContext{Component: process.component}
	phase := process.scenario.startPhase(t, v2ProcessStopMilestone, phaseContext)
	interruptContext, cancel := context.WithTimeout(t.Context(), v2ProcessTerminationGrace)
	defer cancel()
	result, err := process.owned.Interrupt(interruptContext)
	if cleanErr := testprocess.RequireSuccess(result, err); cleanErr != nil {
		recordErr := phase.Fail(v2ActionFailureReason)
		t.Fatalf(
			"interrupt externally owned process tree: run_id=%s operation_id=%s scenario=%s component=%s result=%+v error=%v stdout=%q stderr=%q",
			process.scenario.operation.RunID(), process.scenario.operation.ID(), process.scenario.operation.Scenario(), process.component,
			result, errors.Join(cleanErr, recordErr), process.stdout.diagnosticString(), process.stderr.diagnosticString(),
		)
	}
	process.scenario.succeedPhase(t, phase, phaseContext)
}

func (process *v2Process) wait(t *testing.T) error {
	return process.waitWithin(t, v2ProcessTimeout)
}

func (process *v2Process) waitWithin(t *testing.T, timeout time.Duration) error {
	t.Helper()
	result, err := process.waitResultWithin(t, timeout)
	return testprocess.RequireSuccess(result, err)
}

func (process *v2Process) waitResultWithin(
	t *testing.T,
	timeout time.Duration,
) (testprocess.Result, error) {
	t.Helper()
	phaseContext := v2ProcessPhaseContext{Component: process.component}
	phase := process.scenario.startPhase(t, v2ProcessWaitMilestone, phaseContext)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-process.done:
		process.validateUserTrace(t)
		if process.err != nil {
			return process.result, errors.Join(process.err, phase.Fail(v2ProcessWaitFailureReason))
		}
		return process.result, phase.Succeed(phaseContext)
	case <-timer.C:
		cleanupErr := process.close()
		t.Fatalf(
			"process timeout: run_id=%s operation_id=%s scenario=%s component=%s cleanup=%v stdout=%q stderr=%q",
			process.scenario.operation.RunID(), process.scenario.operation.ID(), process.scenario.operation.Scenario(), process.component,
			cleanupErr, process.stdout.diagnosticString(), process.stderr.diagnosticString(),
		)
		return testprocess.Result{}, context.DeadlineExceeded
	}
}

func waitV2Match(t *testing.T, process *v2Process, expression *regexp.Regexp, stream *processOutputView) string {
	t.Helper()
	phaseContext := v2ProcessPhaseContext{Component: process.component}
	phase := process.scenario.startPhase(t, v2ProcessReadinessMilestone, phaseContext)
	readyContext, cancel := context.WithTimeout(t.Context(), v2ProcessTimeout)
	defer cancel()
	outputStream := testprocess.Stdout
	if stream == process.stderr {
		outputStream = testprocess.Stderr
	}
	match, err := process.owned.WaitForOutput(readyContext, outputStream, expression)
	if err != nil {
		t.Fatalf("process readiness failed: %v", err)
	}
	process.scenario.succeedPhase(t, phase, phaseContext)
	return match[1]
}

func TestLongV2ProcessProgressiveCatalogConcurrentReceiversAndSelection(t *testing.T) {
	requireV2ProcessScenario(t)
	scenario := startV2Scenario(t, v2ProgressiveCatalogScenario)
	binaries := loadE2EBinaries(t)
	root := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(root, "nested", "empty-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "stable.txt"), []byte("root-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "a.txt"), []byte("selected-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "zero.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	relay := startV2Relay(t, scenario)
	share := startV2Process(t, scenario, v2ShareCommandComponent, binaries.wind, "share", root, "--front-url", v2FrontendBaseURL, "--relay", relay.baseURL)
	linkExpression := regexp.MustCompile(`(?m)^Link: (\S+)$`)
	shareLink := waitV2Match(t, share, linkExpression, share.stdout)
	capabilitySecrets := v2CapabilityForbiddenValues(shareLink)
	outputs := []string{
		testoutputroot.New(t).RootPath,
		testoutputroot.New(t).RootPath,
	}
	receivers := make([]*v2Process, 0, len(outputs))
	for _, output := range outputs {
		receivers = append(receivers, startV2Process(
			t, scenario, v2GetCommandComponent, binaries.wind, "get", shareLink, "-o", output,
		))
	}
	for index, receiver := range receivers {
		if err := receiver.wait(t); err != nil {
			t.Fatalf("receiver %d failed: %v; stdout=%q stderr=%q", index, err, receiver.stdout.String(), receiver.stderr.String())
		}
		assertV2File(t, filepath.Join(outputs[index], "tree", "stable.txt"), []byte("root-content"))
		assertV2File(t, filepath.Join(outputs[index], "tree", "nested", "a.txt"), []byte("selected-content"))
		assertV2File(t, filepath.Join(outputs[index], "tree", "zero.bin"), nil)
		if info, err := os.Stat(filepath.Join(outputs[index], "tree", "nested", "empty-dir")); err != nil || !info.IsDir() {
			t.Fatalf("receiver %d empty directory: info=%v err=%v", index, info, err)
		}
		assertV2OutputInventory(t, outputs[index], map[string]bool{
			"tree":                  true,
			"tree/nested":           true,
			"tree/nested/empty-dir": true,
			"tree/nested/a.txt":     false,
			"tree/stable.txt":       false,
			"tree/zero.bin":         false,
		})
	}

	selectedOutput := testoutputroot.New(t).RootPath
	selected := startTracedV2Process(
		t, scenario, v2GetCommandComponent, binaries.wind,
		"get", shareLink, "-o", selectedOutput, "--only", "tree/nested/a.txt",
	)
	selected.forbidStderr(capabilitySecrets...)
	selected.forbidUserTrace(append(capabilitySecrets, root, "tree/nested/a.txt", selectedOutput)...)
	if err := selected.wait(t); err != nil {
		t.Fatalf("selected receiver failed: %v; stdout=%q stderr=%q", err, selected.stdout.String(), selected.stderr.String())
	}
	requireV2UserTraceFact(t, selected, "transfer_settled", "result_status", "success")
	requireV2UserTraceFact(t, selected, "content_scheduling", "purpose", "content")
	assertV2File(t, filepath.Join(selectedOutput, "a.txt"), []byte("selected-content"))
	assertV2OutputInventory(t, selectedOutput, map[string]bool{
		"a.txt": false,
	})

	// Completely unmatched --only selections (including depth >= 3 paths under
	// existing directories and paths under a regular file) must fail before
	// creating any result folder or resumable operation, while leaving a user's
	// own folder under the default synthetic name untouched.
	unmatchedOutput := testoutputroot.New(t).RootPath
	if err := os.MkdirAll(filepath.Join(unmatchedOutput, v2DefaultResultFolder), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, missingPaths := range [][]string{
		{"missing-root", "tree/missing.txt", "tree/nested/missing.txt", "tree/nested/a.txt/sub"},
		{"tree/nested/missing.txt"},
	} {
		args := []string{"get", shareLink, "-o", unmatchedOutput}
		for _, path := range missingPaths {
			args = append(args, "--only", path)
		}
		unmatched := startTracedV2Process(
			t, scenario, v2GetCommandComponent, binaries.wind, args...,
		)
		unmatched.forbidStderr(capabilitySecrets...)
		unmatched.forbidUserTrace(slices.Concat(capabilitySecrets, []string{root, unmatchedOutput}, missingPaths)...)
		result, err := unmatched.waitResultWithin(t, v2ProcessTimeout)
		if cleanErr := testprocess.RequireClean(result, err); cleanErr != nil || *result.ExitCode != v2UsageExitCode {
			t.Fatalf("unmatched receiver (%q): clean=%v result=%+v stdout=%q stderr=%q",
				missingPaths, cleanErr, result, unmatched.stdout.String(), unmatched.stderr.String())
		}
		stderrText := unmatched.stderr.String()
		if !strings.Contains(stderrText, "Not found in this share:") ||
			strings.Contains(stderrText, "Download finished partially") ||
			strings.Contains(stderrText, "Saved partials") {
			t.Fatalf("unmatched receiver (%q) stderr=%q", missingPaths, stderrText)
		}
		for _, path := range missingPaths {
			if !strings.Contains(stderrText, fmt.Sprintf(`--only %q`, path)) {
				t.Fatalf("unmatched receiver (%q) stderr=%q missing %q", missingPaths, stderrText, path)
			}
		}
		assertV2UnmatchedSelectionTrace(t, unmatched, uint64(len(missingPaths)))
		assertV2OutputInventory(t, unmatchedOutput, map[string]bool{v2DefaultResultFolder: true})
		if _, err := os.Lstat(filepath.Join(unmatchedOutput, v2OutputControlDirectory)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("unmatched selection (%q) created control dir: %v", missingPaths, err)
		}
	}

	// A mixed --only selection must deliver its matched file, retire its empty
	// scratch control directory once all matched work is published, report only
	// the missing path without saved-partials or discard noise, and exit 2.
	mixedOutput := testoutputroot.New(t).RootPath
	mixed := startV2Process(
		t, scenario, v2GetCommandComponent, binaries.wind,
		"get", shareLink, "-o", mixedOutput, "--only", "tree/nested/a.txt", "--only", "tree/nested/missing.txt",
	)
	mixedResult, err := mixed.waitResultWithin(t, v2ProcessTimeout)
	if cleanErr := testprocess.RequireClean(mixedResult, err); cleanErr != nil || *mixedResult.ExitCode != v2UsageExitCode {
		t.Fatalf("mixed receiver: clean=%v result=%+v stdout=%q stderr=%q",
			cleanErr, mixedResult, mixed.stdout.String(), mixed.stderr.String())
	}
	assertV2File(t, filepath.Join(mixedOutput, v2DefaultResultFolder, "tree", "nested", "a.txt"), []byte("selected-content"))
	assertV2OutputInventory(t, mixedOutput, map[string]bool{
		v2DefaultResultFolder:                        true,
		v2DefaultResultFolder + "/tree":              true,
		v2DefaultResultFolder + "/tree/nested":       true,
		v2DefaultResultFolder + "/tree/nested/a.txt": false,
	})
	if _, err := os.Lstat(filepath.Join(mixedOutput, v2OutputControlDirectory)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("finished mixed --only left control directory behind: %v", err)
	}
	if mixedStderr := mixed.stderr.String(); !strings.Contains(mixedStderr, `--only "tree/nested/missing.txt"`) ||
		strings.Contains(mixedStderr, `--only "tree/nested/a.txt"`) ||
		strings.Contains(mixedStderr, "Saved partials") ||
		strings.Contains(mixedStderr, "Unfinished owned output was discarded") {
		t.Fatalf("mixed receiver stderr=%q", mixedStderr)
	}
	scenario.requireSuccess(t)
}

func TestLongV2ProcessTransfersExactPayloadOverPionAfterRelayCut(t *testing.T) {
	requireV2ProcessScenario(t)
	scenario := startV2Scenario(t, v2PionRelayCutScenario)
	binaries := loadE2EBinaries(t)
	source := filepath.Join(t.TempDir(), "pion-relay-cut")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	payloadPath := filepath.Join(source, "a-payload.bin")
	writeV2PatternFile(t, payloadPath, v2PionRelayCutPayloadBytes, v2PionRelayCutPayloadSHA256)
	// A later file needs its own revision before any of its blocks can be
	// requested. Its opening timestamp proves the cut interrupted useful work,
	// even when the first file finishes before its process exits.
	if err := os.WriteFile(filepath.Join(source, v2PionRelayCutTailName), []byte(v2PionRelayCutTailPayload), 0o600); err != nil {
		t.Fatal(err)
	}

	proxy := startRelayCutProxy(t, scenario)
	relay := newV2RelayFixture(t, scenario, proxy.Endpoint()).start(t)
	if err := scenario.observe(
		v2RelayProxyForwardMilestone,
		nil,
		func() error { return proxy.ForwardTo(relay.address) },
	); err != nil {
		t.Fatal(err)
	}

	share := startTracedV2Process(
		t,
		scenario,
		v2ShareCommandComponent,
		binaries.wind,
		"share", source, "--front-url", v2FrontendBaseURL,
		"--relay", relay.baseURL,
		"--block-size", fmt.Sprint(v2PionRelayCutBlockBytes),
	)
	shareLink := waitV2Match(t, share, regexp.MustCompile(`(?m)^Link: (\S+)$`), share.stdout)
	capabilitySecrets := v2CapabilityForbiddenValues(shareLink)
	output := testoutputroot.New(t).RootPath
	receiver := startTracedV2Process(
		t, scenario, v2GetCommandComponent, binaries.wind, "get", shareLink, "-o", output,
	)
	receiver.forbidStderr(capabilitySecrets...)
	receiver.forbidUserTrace(append(capabilitySecrets, source, filepath.Base(source), output)...)
	// A data channel becomes useful only after both runtimes own the attached lane.
	// Deriving adoption from both observation streams prevents relay loss from
	// racing sender-side ownership, which the receiver cannot observe.
	waitV2ProcessTrace(t, receiver, v2ReceiverDirectLaneMilestone, testrun.OutcomeSucceeded)
	waitV2ProcessTrace(t, share, v2SenderDirectLaneMilestone, testrun.OutcomeSucceeded)
	select {
	case <-receiver.done:
		t.Fatalf(
			"receiver completed before relay cut; stdout=%q stderr=%q",
			receiver.stdout.String(),
			receiver.stderr.String(),
		)
	default:
	}
	cutPhase := scenario.startPhase(t, v2RelayProxyCutMilestone, nil)
	cutContext, cancelCut := context.WithTimeout(context.Background(), v2ProcessTerminationGrace)
	relayDownstream, proxyErr := proxy.CutAndWait(cutContext)
	cutCompletedAt := time.Now()
	cancelCut()
	if proxyErr != nil {
		t.Fatalf("cut relay proxy: %v", errors.Join(proxyErr, cutPhase.Fail(v2ActionFailureReason)))
	}
	scenario.succeedPhase(t, cutPhase, nil)
	relay.stop(t)
	if relayDownstream == 0 {
		t.Fatal("relay cut observed no bootstrap or signaling traffic")
	}
	if err := receiver.wait(t); err != nil {
		t.Fatalf(
			"receiver failed after authenticated Pion activation and relay cut: %v; stdout=%q stderr=%q",
			err,
			receiver.stdout.String(),
			receiver.stderr.String(),
		)
	}
	// Recent useful traffic can correctly remain Direct + Relay for a short
	// transfer. Verify authenticated delivery instead of a presentation window.
	assertV2UserTraceTransportDiagnostics(t, receiver, "direct", true)
	records, _ := readV5UserTrace(t, receiver.userTracePath, receiver.userTraceCommand)
	if !hasV2DirectRevisionAfter(t, records, cutCompletedAt) {
		t.Fatalf("no content revision opened over a delivering direct lane after relay cut at %s", cutCompletedAt.Format(time.RFC3339Nano))
	}

	outputPath := filepath.Join(output, filepath.Base(source), filepath.Base(payloadPath))
	assertV2FileSHA256(
		t,
		outputPath,
		v2PionRelayCutPayloadBytes,
		v2PionRelayCutPayloadSHA256,
	)
	assertV2File(t, filepath.Join(output, filepath.Base(source), v2PionRelayCutTailName), []byte(v2PionRelayCutTailPayload))
	scenario.requireSuccess(t)
}

func writeV2PatternFile(t *testing.T, filename string, size int64, wantSHA256 string) {
	t.Helper()
	file, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	pattern := make([]byte, v2PionRelayCutBlockBytes)
	for index := range pattern {
		pattern[index] = byte(index)
	}
	digest := sha256.New()
	writer := io.MultiWriter(file, digest)
	remaining := size
	for remaining > 0 {
		next := min(remaining, int64(len(pattern)))
		written, writeErr := writer.Write(pattern[:int(next)])
		if writeErr != nil || written != int(next) {
			_ = file.Close()
			t.Fatalf("write Pion relay-cut fixture: bytes=%d err=%v", written, writeErr)
		}
		remaining -= next
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", digest.Sum(nil)); got != wantSHA256 {
		t.Fatalf("Pion relay-cut fixture SHA-256 = %s, want %s", got, wantSHA256)
	}
}

func assertV2FileSHA256(t *testing.T, filename string, wantBytes int64, wantSHA256 string) string {
	t.Helper()
	information, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	if information.Size() != wantBytes {
		t.Fatalf("%s size = %d, want %d", filename, information.Size(), wantBytes)
	}
	got := v2FileSHA256(t, filename)
	if got != wantSHA256 {
		t.Fatalf("%s SHA-256 = %s, want %s", filename, got, wantSHA256)
	}
	return got
}

func v2FileSHA256(t *testing.T, filename string) string {
	t.Helper()
	file, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	_, copyErr := io.Copy(digest, file)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("hash %s: %v", filename, errors.Join(copyErr, closeErr))
	}
	return fmt.Sprintf("%x", digest.Sum(nil))
}

func assertV2File(t *testing.T, filename string, expected []byte) {
	t.Helper()
	actual, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, expected) {
		t.Fatalf("%s = %q, want %q", filename, actual, expected)
	}
}

func TestLongV2ProcessResumesDurableOutputAfterReceiverCrash(t *testing.T) {
	requireV2ProcessScenario(t)
	scenario := startV2Scenario(t, v2DurableResumeScenario)
	binaries := loadE2EBinaries(t)
	root := filepath.Join(t.TempDir(), "resume-tree")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0x5a}, v2ResumeFileBytes)
	for index := range v2ResumeFileCount {
		name := filepath.Join(root, fmt.Sprintf("file-%03d.bin", index))
		if err := os.WriteFile(name, payload, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	relay := startV2Relay(t, scenario)
	share := startV2Process(
		t, scenario, v2ShareCommandComponent, binaries.wind, "share", root, "--front-url", v2FrontendBaseURL, "--relay", relay.baseURL,
	)
	shareLink := waitV2Match(t, share, regexp.MustCompile(`(?m)^Link: (\S+)$`), share.stdout)
	capabilitySecrets := v2CapabilityForbiddenValues(shareLink)
	privateDiagnosticCanaries := []string{
		"FlushFileBuffers", "ERROR_ACCESS_DENIED", "provider path and detail canary", "win32_error=5",
		strings.Repeat("Z", 64),
	}
	stderrCanaries := append(append([]string(nil), capabilitySecrets...), privateDiagnosticCanaries...)
	traceSafetyOutput := testoutputroot.New(t).RootPath
	if _, err := os.Stat(traceSafetyOutput); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trace-safety destination unexpectedly exists before get: %v", err)
	}
	traceSafetyPath := filepath.Join(t.TempDir(), "retained.ndjson")
	traceSafetyContents := []byte("retained trace evidence\n")
	if err := os.WriteFile(traceSafetyPath, traceSafetyContents, 0o600); err != nil {
		t.Fatal(err)
	}
	traceSafety := startV2Process(
		t, scenario, v2GetCommandComponent, binaries.wind,
		"get", shareLink, "-o", traceSafetyOutput, "--trace", traceSafetyPath,
	)
	traceSafety.forbidStderr(append(append([]string(nil), stderrCanaries...), traceSafetyPath, traceSafetyOutput)...)
	if err := traceSafety.wait(t); err == nil {
		t.Fatalf("get unexpectedly replaced an existing trace; stderr=%q", traceSafety.stderr.String())
	}
	if got, err := os.ReadFile(traceSafetyPath); err != nil || !bytes.Equal(got, traceSafetyContents) {
		t.Fatalf("existing trace changed: contents=%q err=%v", got, err)
	}
	if _, err := os.Stat(traceSafetyOutput); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trace-open failure created the destination: %v", err)
	}
	traceSafetyDiagnostic := traceSafety.stderr.String()
	for _, required := range []string{
		"The trace path already exists",
		"prior evidence was preserved and command/output state was untouched",
		"Choose a new --trace path, use --trace-dir, or omit tracing",
	} {
		if !strings.Contains(traceSafetyDiagnostic, required) {
			t.Fatalf("trace-open failure omitted %q from the owner-safe explanation: %q", required, traceSafetyDiagnostic)
		}
	}
	output := testoutputroot.New(t).RootPath
	firstOutput := filepath.Join(output, "resume-tree", "file-000.bin")

	interrupted := startV2Process(
		t, scenario, v2GetCommandComponent, binaries.wind, "get", shareLink, "-o", output,
	)
	waitV2PublishedFile(t, interrupted, firstOutput)
	interrupted.stop(t)
	resumeList := startV2Process(
		t, scenario, v2ResumeListCommandComponent, binaries.wind,
		"resume", "list", "-o", output,
	)
	resumeList.forbidStderr(append(append([]string(nil), stderrCanaries...), root, filepath.Base(root), output)...)
	if err := resumeList.wait(t); err != nil {
		t.Fatalf("resume list failed over retained output: %v; stdout=%q stderr=%q", err, resumeList.stdout.String(), resumeList.stderr.String())
	}
	retainedOperationID := requireV2ResumeListOperation(t, resumeList.stdout.String())
	if information, err := os.Stat(filepath.Join(output, v2OutputControlDirectory)); err != nil || !information.IsDir() {
		t.Fatalf("resume list did not retain the output control state: info=%v err=%v", information, err)
	}

	resumed := startTracedV2Process(
		t, scenario, v2GetCommandComponent, binaries.wind, "get", shareLink, "-o", output,
	)
	resumed.forbidStderr(stderrCanaries...)
	resumed.forbidUserTrace(append(append([]string(nil), stderrCanaries...), root, filepath.Base(root), "file-000.bin", "file-001.bin", output)...)
	// Recovery loads delivery history and revalidates partial-file witnesses on
	// demand, so it retains a scenario ceiling distinct from readiness.
	if err := resumed.waitWithin(t, v2DurableResumeProcessTimeout); err != nil {
		t.Fatalf(
			"resumed receiver failed: %v; receiver stdout=%q stderr=%q; sender stdout=%q stderr=%q; relay stdout=%q stderr=%q",
			err,
			resumed.stdout.diagnosticString(), resumed.stderr.diagnosticString(),
			share.stdout.diagnosticString(), share.stderr.diagnosticString(),
			relay.stdout.diagnosticString(), relay.stderr.diagnosticString(),
		)
	}
	requireV2UserTraceFact(t, resumed, "transfer_settled", "result_status", "success")
	assertV2UserTraceProductDiagnostics(t, resumed, retainedOperationID)
	// A fresh output session would hit the already-published first path and the
	// no-replace contract would make this command fail. Successful completion is
	// therefore the durable-resume oracle without exposing backend reopen state.
	assertV2File(t, firstOutput, payload)
	assertV2File(t, filepath.Join(output, "resume-tree", fmt.Sprintf("file-%03d.bin", v2ResumeFileCount-1)), payload)
	scenario.requireSuccess(t)
}

func requireV2ResumeListOperation(t *testing.T, output string) string {
	t.Helper()
	status := regexp.MustCompile(`(?m)^resume_list_status="ready" operations=1 registry_unknown=false\r?$`)
	if !status.MatchString(output) {
		t.Fatalf("resume list did not report one ready retained operation: %q", output)
	}
	operation := regexp.MustCompile(`(?m)^resume_operation=1 state="(incomplete|resumable)" operation_id="([0-9a-f]{32})" running=false item-blocked=0\r?$`)
	match := operation.FindStringSubmatch(output)
	if len(match) != 3 {
		t.Fatalf("resume list did not report the retained operation as incomplete or resumable: %q", output)
	}
	return match[2]
}

func waitV2PublishedFile(t *testing.T, process *v2Process, filename string) {
	t.Helper()
	phaseContext := v2ProcessPhaseContext{Component: process.component}
	phase := process.scenario.startPhase(t, v2ArtifactCheckpointMilestone, phaseContext)
	deadline := time.Now().Add(v2ProcessTimeout)
	for time.Now().Before(deadline) {
		if information, err := os.Stat(filename); err == nil && information.Size() == v2ResumeFileBytes {
			select {
			case <-process.done:
				t.Fatalf("receiver completed before the crash checkpoint; stdout=%q stderr=%q", process.stdout.String(), process.stderr.String())
			default:
				process.scenario.succeedPhase(t, phase, phaseContext)
				return
			}
		}
		select {
		case <-process.done:
			t.Fatalf("receiver exited before publishing the crash checkpoint: %v; stdout=%q stderr=%q", process.err, process.stdout.String(), process.stderr.String())
		default:
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("receiver did not publish the crash checkpoint; stdout=%q stderr=%q", process.stdout.String(), process.stderr.String())
}

func assertV2OutputInventory(t *testing.T, root string, expected map[string]bool) {
	t.Helper()
	remaining := make(map[string]bool, len(expected))
	maps.Copy(remaining, expected)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if relative == v2OutputControlDirectory {
			if !entry.IsDir() {
				return fmt.Errorf("output control namespace is not a directory")
			}
			// Recovery metadata has its own durable-state tests. This oracle owns the
			// complete user-visible namespace and admits only its reserved sibling.
			return filepath.SkipDir
		}
		wantDirectory, ok := remaining[relative]
		if !ok {
			return fmt.Errorf("unexpected output artifact %q", relative)
		}
		if entry.IsDir() != wantDirectory {
			return fmt.Errorf("output artifact %q directory=%t want=%t", relative, entry.IsDir(), wantDirectory)
		}
		delete(remaining, relative)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("output inventory is missing artifacts: %#v", remaining)
	}
}

func assertV2UnmatchedSelectionTrace(t *testing.T, process *v2Process, wantMissing uint64) {
	t.Helper()
	records, _ := readV5UserTrace(t, process.userTracePath, process.userTraceCommand)
	var sawUnmatched, sawFailed bool
	var liveSessionID, unmatchedSessionID string
	for _, record := range records {
		switch record.Event {
		case "receive_generation_changed":
			if record.Correlation != nil && record.Correlation.ProtocolSessionID != "" {
				liveSessionID = record.Correlation.ProtocolSessionID
			}
		case "receive.selection_unmatched":
			var got string
			if err := json.Unmarshal(record.Payload["missing_selection_count"], &got); err != nil || got != strconv.FormatUint(wantMissing, 10) {
				t.Fatalf("receive.selection_unmatched missing_selection_count = %s (err=%v), want %q",
					string(record.Payload["missing_selection_count"]), err, strconv.FormatUint(wantMissing, 10))
			}
			if record.Correlation != nil {
				unmatchedSessionID = record.Correlation.ProtocolSessionID
			}
			sawUnmatched = true
		case "command_failed":
			var exitCode int
			if err := json.Unmarshal(record.Payload["exit_code"], &exitCode); err != nil || exitCode != v2UsageExitCode {
				t.Fatalf("command_failed exit_code = %s (err=%v), want %d",
					string(record.Payload["exit_code"]), err, v2UsageExitCode)
			}
			sawFailed = true
		case "transfer_settled":
			t.Fatalf("unmatched selection unexpectedly settled a transfer job")
		}
	}
	if !sawUnmatched || !sawFailed {
		t.Fatalf("unmatched selection trace missing expected events: unmatched=%t failed=%t", sawUnmatched, sawFailed)
	}
	if liveSessionID == "" || unmatchedSessionID != liveSessionID {
		t.Fatalf("receive.selection_unmatched protocol_session_id = %q, want live session %q", unmatchedSessionID, liveSessionID)
	}
}
