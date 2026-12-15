package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/internal/diaglog"
)

func TestSharePublicationFailureStopsAndJoinsService(t *testing.T) {
	for _, test := range []struct {
		name              string
		invalidCapability bool
		shortWrite        bool
		cleanupError      error
		exitCode          int
		failure           engine.FailureCode
	}{
		{name: "encoding", invalidCapability: true, exitCode: ExitUsage, failure: engine.FailureCapabilityInvalid},
		{name: "output", exitCode: ExitFailure, failure: engine.FailurePublication},
		{name: "partial output", shortWrite: true, exitCode: ExitFailure, failure: engine.FailurePublication},
		{name: "output and cleanup", cleanupError: errors.New("relay cleanup failed"), exitCode: ExitFailure, failure: engine.FailurePublication},
	} {
		t.Run(test.name, func(t *testing.T) {
			relays := &cliShareRelays{
				accepting: make(chan struct{}), stopped: make(chan struct{}), cleanupStarted: make(chan context.Context, 1),
				cleanupRelease: make(chan struct{}), cleanupError: test.cleanupError,
			}
			prefetchStarted, sourceClosed := make(chan struct{}), make(chan struct{})
			ctx, cancel := context.WithCancel(context.Background())
			trace := newFakeUserTrace(diaglog.RunStatus{})
			app := &App{
				Stdout: &startedShareFailureWriter{ctx: ctx, accepting: relays.accepting, prefetched: prefetchStarted, short: test.shortWrite},
				Stderr: io.Discard,
				engineConfig: engine.Config{Share: engine.ShareDependencies{
					Prepare: func(ctx context.Context, config liveshare.SenderConfig) (engine.PreparedShare, error) {
						prepared, err := liveshare.PrepareSender(ctx, config)
						if prepared == nil {
							return nil, err
						}
						return &publicationPreparedShare{PreparedSender: prepared, invalidCapability: test.invalidCapability,
							prefetchStarted: prefetchStarted, closed: sourceClosed}, err
					},
					Relays:      func(context.Context, []relayprofile.Registration) (engine.ShareRelays, error) { return relays, nil },
					PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
				}},
				openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
					return trace, nil
				},
			}
			result, finished := make(chan int, 1), make(chan struct{})
			release := sync.OnceFunc(func() { close(relays.cleanupRelease) })
			t.Cleanup(func() {
				cancel()
				release()
				select {
				case <-finished:
				case <-time.After(cliShareCancellationTimeout):
					t.Error("failed share did not settle during cleanup")
				}
			})
			root, tracePath := t.TempDir(), filepath.Join(t.TempDir(), "share.ndjson")
			go func() {
				defer close(finished)
				result <- app.Run(ctx, []string{"share", root, "--relay", relays.ReadyRelayURL(), "--front-url", "https://front.example", "--trace", tracePath})
			}()
			select {
			case cleanup := <-relays.cleanupStarted:
				if cleanup.Err() != nil {
					t.Fatalf("output failure canceled cleanup: %v", cleanup.Err())
				}
			case code := <-result:
				t.Fatalf("command returned %d without cleaning up its running share", code)
			case <-time.After(cliShareCancellationTimeout):
				t.Fatal("output failure did not stop the share")
			}
			select {
			case code := <-result:
				t.Fatalf("command returned %d before cleanup completed", code)
			case <-sourceClosed:
				t.Fatal("source released before relay cleanup completed")
			default:
			}
			release()
			select {
			case code := <-result:
				if code != test.exitCode {
					t.Fatalf("exit=%d want=%d", code, test.exitCode)
				}
			case <-time.After(cliShareCancellationTimeout):
				t.Fatal("command did not return its publication error")
			}
			select {
			case <-sourceClosed:
			default:
				t.Fatal("command returned with source ownership still live")
			}
			var commandFailures, settlements int
			for _, rec := range trace.recorded() {
				switch rec.Event {
				case "command_failed":
					commandFailures++
					var p struct {
						Failure struct {
							Code string `json:"code"`
						} `json:"failure"`
						CleanupFailure *struct {
							Code string `json:"code"`
						} `json:"cleanup_failure"`
					}
					decodeRecordPayload(t, rec.Payload, &p)
					if p.Failure.Code != string(test.failure) || (p.CleanupFailure != nil) != (test.cleanupError != nil) {
						t.Fatalf("publication failure lost or cleanup mismatch: %+v", p)
					}
				case "engine_task_observed":
					var p struct {
						Stage          string `json:"stage"`
						Outcome        string `json:"outcome"`
						CleanupFailure *struct {
							Code string `json:"code"`
						} `json:"cleanup_failure"`
					}
					decodeRecordPayload(t, rec.Payload, &p)
					if p.Stage != "task_settled" {
						continue
					}
					settlements++
					wantOutcome := "stopped"
					if test.cleanupError != nil {
						wantOutcome = "failed"
					}
					if p.Outcome != wantOutcome || (p.CleanupFailure != nil) != (test.cleanupError != nil) {
						t.Fatalf("service settlement was replaced by presentation failure: %+v", p)
					}
				}
			}
			if commandFailures != 1 || settlements != 1 {
				t.Fatalf("command failures=%d engine settlements=%d", commandFailures, settlements)
			}
		})
	}
}

type publicationPreparedShare struct {
	*liveshare.PreparedSender
	invalidCapability       bool
	prefetchStarted, closed chan struct{}
}

func (prepared *publicationPreparedShare) Capability() link.Link {
	if prepared.invalidCapability {
		return link.Link{}
	}
	return prepared.PreparedSender.Capability()
}

func (prepared *publicationPreparedShare) NewRuntimeFactory(config liveshare.RuntimeFactoryConfig) (engine.ShareSessionFactory, error) {
	return prepared.PreparedSender.NewRuntimeFactory(config)
}

func (prepared *publicationPreparedShare) StartRootPrefetch() {
	prepared.PreparedSender.StartRootPrefetch()
	close(prepared.prefetchStarted)
}

func (prepared *publicationPreparedShare) Close() error {
	defer close(prepared.closed)
	return prepared.PreparedSender.Close()
}

type startedShareFailureWriter struct {
	ctx                   context.Context
	accepting, prefetched <-chan struct{}
	short                 bool
}

func (writer *startedShareFailureWriter) Write(payload []byte) (int, error) {
	for _, started := range []<-chan struct{}{writer.accepting, writer.prefetched} {
		select {
		case <-started:
		case <-writer.ctx.Done():
			return 0, writer.ctx.Err()
		}
	}
	if writer.short {
		return len(payload) - 1, nil
	}
	return 0, errors.New("stdout failed after service startup")
}

func TestShareAliasPublishesExactSelectedRoots(t *testing.T) {
	workDir := t.TempDir()
	for _, name := range []string{"notes.txt", "config", "share", "-weird"} {
		if err := os.WriteFile(filepath.Join(workDir, name), []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(workDir)

	tests := []struct {
		name       string
		args       []string
		wantRoots  []string
		wantPrefix string
		wantKey    bool
	}{
		{
			name:       "bare file",
			args:       []string{"s", "notes.txt", "--relay", "https://relay.example", "--front-url", "https://front.example"},
			wantRoots:  []string{"notes.txt"},
			wantPrefix: "Link: https://front.example/",
		},
		{
			name:       "a directory and explicit children keep their own entries",
			args:       []string{"s", ".", "notes.txt", "config", "./notes.txt", "--relay", "https://relay.example", "--front-url", "https://front.example"},
			wantRoots:  []string{filepath.Base(workDir), "notes.txt", "config"},
			wantPrefix: "Link: https://front.example/",
		},
		{
			name:       "leading and interleaved options",
			args:       []string{"s", "--split-key", "-v", "notes.txt", "--relay", "https://relay.example", "--front-url", "https://front.example"},
			wantRoots:  []string{"notes.txt"},
			wantPrefix: "Bare link: https://front.example/",
			wantKey:    true,
		},
		{
			name:       "subcommand-named paths",
			args:       []string{"s", "share", "config", "--relay", "https://relay.example", "--front-url", "https://front.example"},
			wantRoots:  []string{"share", "config"},
			wantPrefix: "Link: https://front.example/",
		},
		{
			name:       "dash-prefixed path after option terminator",
			args:       []string{"s", "--relay", "https://relay.example", "--front-url", "https://front.example", "--", "-weird"},
			wantRoots:  []string{"-weird"},
			wantPrefix: "Link: https://front.example/",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			relays := &cliShareRelays{
				stopped:        make(chan struct{}),
				cleanupStarted: make(chan context.Context, 1),
				cleanupRelease: make(chan struct{}),
			}
			close(relays.cleanupRelease)

			var (
				selectedRoots []string
				stdout        bytes.Buffer
			)
			stderr := &lockedTestBuffer{}
			app := &App{
				Stdout: &cancelOnWriteBuffer{buf: &stdout, cancel: cancel},
				Stderr: stderr,
				Stdin:  strings.NewReader(""),
				engineConfig: engine.Config{Share: engine.ShareDependencies{
					Prepare: func(ctx context.Context, config liveshare.SenderConfig) (engine.PreparedShare, error) {
						baseSource := config.Source
						config.Source = liveshare.FileSourceFactoryFunc(func(ctx context.Context, sourceCtx liveshare.FileSourceContext) (liveshare.FileSource, error) {
							source, err := baseSource.OpenFileSource(ctx, sourceCtx)
							if err == nil && source != nil {
								for _, root := range source.SelectedRoots() {
									selectedRoots = append(selectedRoots, root.Entry().Name())
								}
							}
							return source, err
						})
						prepared, err := liveshare.PrepareSender(ctx, config)
						if prepared == nil {
							return nil, err
						}
						return preparedShareAdapter{PreparedSender: prepared}, err
					},
					Relays:      func(context.Context, []relayprofile.Registration) (engine.ShareRelays, error) { return relays, nil },
					PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
				}},
			}

			code := app.Run(ctx, test.args)
			app.closeTerminalOutput()
			if code != ExitOK {
				t.Fatalf("args=%v exit=%d stderr=%q stdout=%q", test.args, code, stderr.String(), stdout.String())
			}
			if !slices.Equal(selectedRoots, test.wantRoots) {
				t.Fatalf("selected roots = %v, want %v", selectedRoots, test.wantRoots)
			}
			published := stdout.String()
			if !strings.HasPrefix(published, test.wantPrefix) {
				t.Fatalf("stdout=%q want prefix %q", published, test.wantPrefix)
			}
			if test.wantKey && !strings.Contains(published, "\nKey: ") {
				t.Fatalf("split-key stdout=%q missing key line", published)
			}
		})
	}
}

type preparedShareAdapter struct {
	*liveshare.PreparedSender
}

func (prepared preparedShareAdapter) NewRuntimeFactory(config liveshare.RuntimeFactoryConfig) (engine.ShareSessionFactory, error) {
	return prepared.PreparedSender.NewRuntimeFactory(config)
}

func TestShareResultReportsOrthogonalCleanupFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ready    bool
		class    engine.FailureClass
		err      error
		cleanup  error
		cleanCls engine.FailureClass
		wantExit int
		present  []string
		absent   []string
	}{
		{
			name:     "published cleanup-only failure reports cleanup once",
			ready:    true,
			class:    engine.FailureNetwork,
			cleanup:  context.DeadlineExceeded,
			cleanCls: engine.FailureNetwork,
			wantExit: ExitNetwork,
			present:  []string{"Sharing failed: The operation timed out."},
			absent:   []string{"Cleanup also failed:"},
		},
		{
			name:     "unpublished cleanup-only failure reports cleanup once",
			ready:    false,
			class:    engine.FailureLocal,
			cleanup:  context.DeadlineExceeded,
			cleanCls: engine.FailureLocal,
			wantExit: ExitFailure,
			present:  []string{"The operation timed out."},
			absent:   []string{"Cleanup also failed:"},
		},
		{
			name:     "published primary and same-type cleanup failures both render",
			ready:    true,
			class:    engine.FailureNetwork,
			err:      context.DeadlineExceeded,
			cleanup:  context.DeadlineExceeded,
			cleanCls: engine.FailureLocal,
			wantExit: ExitNetwork,
			present: []string{
				"Cleanup also failed: The operation timed out.",
				"Sharing failed: The operation timed out.",
			},
		},
		{
			name:     "unpublished primary and cleanup failures keep primary exit and surface cleanup",
			ready:    false,
			class:    engine.FailureUsage,
			err:      errors.New("invalid source"),
			cleanup:  context.DeadlineExceeded,
			cleanCls: engine.FailureLocal,
			wantExit: ExitUsage,
			present: []string{
				"Cleanup also failed: The operation timed out.",
				"An unexpected error occurred.",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, stderr := newSourceDriftReportingApp(t)
			trace := newFakeUserTrace(diaglog.RunStatus{})
			app.openUserTrace = func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
				return trace, nil
			}
			runtime, err := app.newCommandRuntime(commandShare, testExactTraceOptions(filepath.Join(t.TempDir(), "share.ndjson")))
			if err != nil {
				t.Fatal(err)
			}
			result := engine.TaskResult[engine.ShareResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: tc.class,
				Err:          tc.err,
				CleanupError: tc.cleanup,
				CleanupClass: tc.cleanCls,
				Value:        engine.ShareResult{Ready: tc.ready},
			}
			code := reportShareResult(runtime, result, nil, nil, "")
			runtime.Close()
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, tc.wantExit, stderr.String())
			}
			assertContainsAndExcludes(t, stderr.String(), tc.present, tc.absent)
			wantSecondary := tc.err != nil && tc.cleanup != nil
			if wantSecondary {
				summaryIdx := strings.Index(stderr.String(), tc.present[len(tc.present)-1])
				cleanupIdx := strings.Index(stderr.String(), "Cleanup also failed:")
				if cleanupIdx < 0 || summaryIdx < 0 || summaryIdx >= cleanupIdx {
					t.Fatalf("secondary cleanup must follow primary summary: %q", stderr.String())
				}
			}
			wantEvent := "sharing_stopped"
			if !tc.ready {
				wantEvent = "command_failed"
			}
			foundTerminal := false
			for _, rec := range trace.recorded() {
				if rec.Event != wantEvent {
					continue
				}
				foundTerminal = true
				var payload struct {
					Failure *struct {
						Code string `json:"code"`
					} `json:"failure"`
					CleanupFailure *struct {
						Code string `json:"code"`
					} `json:"cleanup_failure"`
				}
				decodeRecordPayload(t, rec.Payload, &payload)
				if payload.Failure == nil || (payload.CleanupFailure != nil) != wantSecondary {
					t.Fatalf("%s trace payload = %+v, wantSecondary=%t", wantEvent, payload, wantSecondary)
				}
			}
			if !foundTerminal {
				t.Fatalf("missing terminal %s trace record: %+v", wantEvent, trace.recorded())
			}
		})
	}
}
