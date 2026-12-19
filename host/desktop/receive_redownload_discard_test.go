package desktop

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestReceiveRedownloadHaltsOnGenericDiscardFailureWithoutStrandingCheckpoint(t *testing.T) {
	cases := []struct {
		name           string
		initialOutcome engine.Outcome
		initialErr     error
		discardErr     error
		wantState      ReceiveTransferState
		wantEngineCode string
	}{
		{
			name:           "paused transfer with busy discard error",
			initialOutcome: engine.OutcomePaused,
			discardErr:     recovery.ErrBusy,
			wantState:      ReceiveTransferPaused,
			wantEngineCode: string(engine.FailureOutputBusy),
		},
		{
			name:           "partial transfer with permission error",
			initialOutcome: engine.OutcomePartial,
			discardErr:     fs.ErrPermission,
			wantState:      ReceiveTransferPartial,
		},
		{
			name:           "failed transfer with generic io error",
			initialOutcome: engine.OutcomeFailed,
			initialErr:     errors.New("checkpoint mismatch"),
			discardErr:     errors.New("disk I/O error"),
			wantState:      ReceiveTransferFailed,
		},
		{
			name:           "cancelled transfer maps discard error to failed",
			initialOutcome: engine.OutcomeCancelled,
			discardErr:     recovery.ErrBusy,
			wantState:      ReceiveTransferFailed,
			wantEngineCode: string(engine.FailureOutputBusy),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fullURL, _, _ := testReceiveLinks(t)
			destRoot := t.TempDir()
			var oldOpID, newOpID receivecontract.OperationID
			oldOpID[0] = 0xe1
			newOpID[0] = 0xe2

			var (
				mu           sync.Mutex
				startCalls   int
				discardCalls int
				allowDiscard bool
				loggedEvents []string
				retainedOps  = []recovery.Operation{
					{
						ID:    oldOpID,
						State: recovery.OperationResumable,
						Retained: &recovery.RetainedMetadata{
							DestinationName: "archive.bin",
							PhysicalName:    "archive.bin",
							EntryKind:       recovery.OperationKindFile,
							StagedBytes:     4096,
						},
					},
				}
			)
			firstTask := newFakeReceiveTask(engine.TaskID("rx-first"), filepath.Join(destRoot, "archive.bin"))
			secondTask := newFakeReceiveTask(engine.TaskID("rx-second"), filepath.Join(destRoot, "archive.bin"))

			app := newApplication("sess", dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log: func(event string, _ any) {
					mu.Lock()
					loggedEvents = append(loggedEvents, event)
					mu.Unlock()
				},
				startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					mu.Lock()
					startCalls++
					call := startCalls
					mu.Unlock()
					if call == 1 {
						return firstTask, nil
					}
					if req.Admission != engine.ReceiveRedownload {
						t.Errorf("second startReceive admission = %v, want ReceiveRedownload", req.Admission)
					}
					secondTask.updateProgress(10_000, 1_000, 0, 500, engine.ContentPathRelay)
					return secondTask, nil
				},
				listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
					mu.Lock()
					defer mu.Unlock()
					out := make([]recovery.Operation, len(retainedOps))
					copy(out, retainedOps)
					return recovery.Snapshot{Operations: out}, nil
				},
				discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
					mu.Lock()
					defer mu.Unlock()
					discardCalls++
					if !allowDiscard {
						return recovery.DiscardReport{}, tc.discardErr
					}
					retainedOps = nil
					return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })

			if res := app.execute(Request{ID: "0", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
				t.Fatalf("refresh retained: %+v", res.Error)
			}
			if res := app.execute(Request{
				ID:          "1",
				Command:     "receive_download",
				OperationID: "dl-rd-err",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
				Outcome: tc.initialOutcome,
				Err:     tc.initialErr,
				Value: engine.ReceiveResult{
					Operation:   oldOpID,
					Destination: filepath.Join(destRoot, "archive.bin"),
					Transfer: transfer.JobResult{
						Progress: transfer.ReceiveProgressSnapshot{
							DiscoveredFiles:      1,
							DiscoveredBytes:      10_000,
							VerifiedBytes:        4_096,
							RestartReusableBytes: 4_096,
							Discovery:            transfer.DiscoveryComplete,
							CountersExact:        true,
						},
					},
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					},
				},
			})
			initial := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-rd-err" && s.Receives[0].CanRedownload
			})

			res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-rd-err"})
			if res.Error != nil {
				t.Fatalf("redownload: %+v", res.Error)
			}
			previous := initial.Receives[0].Attempt
			if preparing := res.Snapshot.Receives[0]; preparing.Attempt != previous+1 || preparing.StartedAttempt != previous {
				t.Fatalf("pending cleanup reported a new engine attempt: %+v", preparing)
			}
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 &&
					s.Receives[0].OperationID == "dl-rd-err" &&
					s.Receives[0].CleanupError != nil &&
					s.Receives[0].CleanupError.Code == receiveDiscardFailedCode
			})
			rx := snap.Receives[0]
			if rx.Attempt != previous+1 || rx.StartedAttempt != previous {
				t.Fatalf("discard failure: attempt=%d started=%d", rx.Attempt, rx.StartedAttempt)
			}
			if rx.State != tc.wantState {
				t.Fatalf("state after discard error = %q, want %q (view=%+v)", rx.State, tc.wantState, rx)
			}
			if rx.Error != nil || rx.CleanupScope != receiveCleanupScopeOutput {
				t.Fatalf("discard error must use output cleanup slot only, got %+v", rx)
			}
			if tc.wantEngineCode != "" && rx.CleanupError.EngineCode != tc.wantEngineCode {
				t.Fatalf("engine code = %q, want %q", rx.CleanupError.EngineCode, tc.wantEngineCode)
			}
			if rx.ReceiveOperationID != encodeIdentity(oldOpID[:]) || !rx.CanDiscard || rx.CanDismiss || !rx.CanRedownload {
				t.Fatalf("checkpoint ownership or actions corrupted after discard failure: %+v", rx)
			}
			if rx.RestartReusableBytes != 4_096 {
				t.Fatalf("restart reusable bytes = %d, want 4096", rx.RestartReusableBytes)
			}

			mu.Lock()
			gotStarts := startCalls
			sawFailureLog := slices.Contains(loggedEvents, "host.receive_redownload_discard_failed")
			eventsSnapshot := slices.Clone(loggedEvents)
			mu.Unlock()
			if gotStarts != 1 {
				t.Fatalf("startReceive calls = %d, want 1 (must not launch fresh redownload after discard error)", gotStarts)
			}
			if !sawFailureLog {
				t.Fatalf("expected host.receive_redownload_discard_failed log, got %v", eventsSnapshot)
			}

			// Retrying redownload after the transient failure clears must discard and start fresh.
			mu.Lock()
			allowDiscard = true
			mu.Unlock()
			if res := app.execute(Request{ID: "3", Command: "receive_redownload", OperationID: "dl-rd-err"}); res.Error != nil {
				t.Fatalf("retry redownload: %+v", res.Error)
			}
			retry := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				mu.Lock()
				calls := startCalls
				mu.Unlock()
				return calls == 2 && len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
			})
			if got := retry.Receives[0]; got.Attempt != rx.Attempt+1 || got.StartedAttempt != got.Attempt {
				t.Fatalf("discard and launch must share one attempt: %+v after %d", got, rx.Attempt)
			}
			secondTask.finish(engine.TaskResult[engine.ReceiveResult]{
				Outcome: engine.OutcomeSuccess,
				Value: engine.ReceiveResult{
					Operation:   newOpID,
					Destination: filepath.Join(destRoot, "archive.bin"),
				},
			})
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
			})
		})
	}
}

func TestReceiveRedownloadInvalidatesInFlightRetainedScanOnSuccess(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var oldOpID, newOpID receivecontract.OperationID
	oldOpID[0] = 0xe3
	newOpID[0] = 0xe4

	var (
		mu             sync.Mutex
		scanCount      int
		discarded      bool
		staleScanReady = make(chan struct{})
		releaseStale   = make(chan struct{})
		staleDone      = make(chan struct{})
		postScanDone   = make(chan struct{})
	)
	firstTask := newFakeReceiveTask(engine.TaskID("rx-race-1"), filepath.Join(destRoot, "file.bin"))
	secondTask := newFakeReceiveTask(engine.TaskID("rx-race-2"), filepath.Join(destRoot, "file.bin"))

	staleOp := recovery.Operation{
		ID:    oldOpID,
		State: recovery.OperationResumable,
		Retained: &recovery.RetainedMetadata{
			DestinationName: "file.bin",
			PhysicalName:    "file.bin",
			EntryKind:       recovery.OperationKindFile,
			StagedBytes:     2048,
		},
	}

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			if req.Admission == engine.ReceiveRedownload {
				secondTask.updateProgress(10_000, 100, 0, 100, engine.ContentPathRelay)
				return secondTask, nil
			}
			return firstTask, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			scanCount++
			call := scanCount
			wasDiscarded := discarded
			mu.Unlock()
			// Scan #1 is triggered by receive_refresh_retained after the initial
			// transfer pauses: hold it in flight with pre-discard disk state while
			// redownload discards oldOpID and clears tr.receiveOpID.
			if call == 2 {
				close(staleScanReady)
				<-releaseStale
				defer close(staleDone)
				return recovery.Snapshot{Operations: []recovery.Operation{staleOp}}, nil
			}
			if wasDiscarded {
				select {
				case <-postScanDone:
				default:
					close(postScanDone)
				}
				return recovery.Snapshot{}, nil
			}
			return recovery.Snapshot{Operations: []recovery.Operation{staleOp}}, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			discarded = true
			mu.Unlock()
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	// Establish discoveryRoot (scan #1) before starting the transfer.
	if res := app.execute(Request{ID: "0", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("initial refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == retainedViewID(destRoot, oldOpID)
	})

	if res := app.execute(Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "dl-ghost",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	firstTask.updateProgress(10_000, 2048, 2048, 0, engine.ContentPathRelay)
	// Settling schedules retained scan #2, which blocks on releaseStale with oldOpID.
	firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePaused,
		Value: engine.ReceiveResult{
			Operation:   oldOpID,
			Destination: filepath.Join(destRoot, "file.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	<-staleScanReady
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-ghost" && s.Receives[0].CanRedownload
	})

	if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-ghost"}); res.Error != nil {
		t.Fatalf("redownload: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-ghost" && s.Receives[0].State == ReceiveTransferDownloading
	})

	// Release the pre-discard scan after startFreshRedownloadLocked cleared tr.receiveOpID,
	// then join all app.work goroutines so both stale and post-discard callbacks have run.
	close(releaseStale)
	<-staleDone
	<-postScanDone
	app.work.Wait()

	snap := app.execute(Request{ID: "3", Command: "list"}).Snapshot
	if snap == nil || len(snap.Receives) != 1 || snap.Receives[0].OperationID != "dl-ghost" {
		t.Fatalf("stale pre-discard scan resurrected ghost row: %+v", snap)
	}

	secondTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeSuccess,
		Value: engine.ReceiveResult{
			Operation:   newOpID,
			Destination: filepath.Join(destRoot, "file.bin"),
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
	})
}

func TestReceiveRedownloadAndDiscardProceedWhenScratchAlreadyAbsentOrCloseFails(t *testing.T) {
	t.Run("real filesystem missing scratch dir or missing op dir", func(t *testing.T) {
		for _, withControlDir := range []bool{false, true} {
			name := "missing_control_dir"
			if withControlDir {
				name = "missing_op_dir"
			}
			t.Run(name, func(t *testing.T) {
				fullURL, _, _ := testReceiveLinks(t)
				destRoot := t.TempDir()
				if withControlDir {
					if err := os.MkdirAll(filepath.Join(destRoot, ".windshare-tmp"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				var absentOpID receivecontract.OperationID
				absentOpID[0] = 0xe5

				var (
					mu         sync.Mutex
					startCalls int
				)
				firstTask := newFakeReceiveTask(engine.TaskID("rx-abs-1"), filepath.Join(destRoot, "doc.pdf"))
				secondTask := newFakeReceiveTask(engine.TaskID("rx-abs-2"), filepath.Join(destRoot, "doc.pdf"))

				app := newApplication("sess", dependencies{
					defaultFrontend: "https://front.example",
					load:            func() (relayconfig.Config, error) { return configured(), nil },
					close:           func(context.Context) error { return nil },
					log:             func(string, any) {},
					startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
						mu.Lock()
						startCalls++
						call := startCalls
						mu.Unlock()
						if call == 1 {
							return firstTask, nil
						}
						if req.Admission != engine.ReceiveRedownload {
							t.Errorf("redownload admission = %v, want ReceiveRedownload", req.Admission)
						}
						secondTask.updateProgress(5_000, 500, 0, 500, engine.ContentPathRelay)
						return secondTask, nil
					},
					discardReceive: func(ctx context.Context, root string, id receivecontract.OperationID, policy receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
						return filesystem.Recovery(filesystem.RecoveryConfig{RootPath: root}).Discard(ctx, id, policy)
					},
				})
				t.Cleanup(func() { _ = app.close() })

				if res := app.execute(Request{
					ID:          "1",
					Command:     "receive_download",
					OperationID: "dl-abs",
					Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
				}); res.Error != nil {
					t.Fatalf("download: %+v", res.Error)
				}
				firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeFailed,
					Err:     errors.New("conflict"),
					Value: engine.ReceiveResult{
						Operation:   absentOpID,
						Destination: filepath.Join(destRoot, "doc.pdf"),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					return len(s.Receives) == 1 && s.Receives[0].CanRedownload && s.Receives[0].CanDiscard
				})

				if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-abs"}); res.Error != nil {
					t.Fatalf("redownload with absent scratch: %+v", res.Error)
				}
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					mu.Lock()
					calls := startCalls
					mu.Unlock()
					return calls == 2 && len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
				})

				// Also verify receive_discard removes a row cleanly when its scratch is already absent.
				secondTask.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomePaused,
					Value: engine.ReceiveResult{
						Operation:   absentOpID,
						Destination: filepath.Join(destRoot, "doc.pdf"),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					return len(s.Receives) == 1 && s.Receives[0].CanDiscard
				})
				if res := app.execute(Request{ID: "3", Command: "receive_discard", OperationID: "dl-abs"}); res.Error != nil {
					t.Fatalf("discard absent scratch: %+v", res.Error)
				}
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					return len(s.Receives) == 0
				})
			})
		}
	})

	t.Run("real filesystem deleted destination root proceeds to redownload and discard", func(t *testing.T) {
		fullURL, _, _ := testReceiveLinks(t)
		parentDir := t.TempDir()
		destRoot := filepath.Join(parentDir, "removed-downloads")
		if err := os.MkdirAll(destRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		var absentOpID receivecontract.OperationID
		absentOpID[0] = 0xe6

		var (
			mu         sync.Mutex
			startCalls int
		)
		firstTask := newFakeReceiveTask(engine.TaskID("rx-rmroot-1"), filepath.Join(destRoot, "clip.mp4"))
		secondTask := newFakeReceiveTask(engine.TaskID("rx-rmroot-2"), filepath.Join(destRoot, "clip.mp4"))

		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				mu.Lock()
				startCalls++
				call := startCalls
				mu.Unlock()
				if call == 1 {
					return firstTask, nil
				}
				secondTask.updateProgress(5_000, 100, 0, 100, engine.ContentPathRelay)
				return secondTask, nil
			},
			discardReceive: func(ctx context.Context, root string, id receivecontract.OperationID, policy receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				return filesystem.Recovery(filesystem.RecoveryConfig{RootPath: root}).Discard(ctx, id, policy)
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-rmroot",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomePaused,
			Value: engine.ReceiveResult{
				Operation:   absentOpID,
				Destination: filepath.Join(destRoot, "clip.mp4"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanRedownload
		})

		if err := os.RemoveAll(destRoot); err != nil {
			t.Fatal(err)
		}
		if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-rmroot"}); res.Error != nil {
			t.Fatalf("redownload after destination root removed: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			mu.Lock()
			calls := startCalls
			mu.Unlock()
			return calls == 2 && len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
		})

		secondTask.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomePaused,
			Value: engine.ReceiveResult{
				Operation:   absentOpID,
				Destination: filepath.Join(destRoot, "clip.mp4"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanDiscard
		})
		if res := app.execute(Request{ID: "3", Command: "receive_discard", OperationID: "dl-rmroot"}); res.Error != nil {
			t.Fatalf("discard after destination root removed: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 0
		})
	})

	t.Run("discarded report with trailing close error retires cleanly and logs", func(t *testing.T) {
		fullURL, _, _ := testReceiveLinks(t)
		destRoot := t.TempDir()
		var opID receivecontract.OperationID
		opID[0] = 0xe7

		var (
			mu           sync.Mutex
			startCalls   int
			loggedEvents []string
		)
		firstTask := newFakeReceiveTask(engine.TaskID("rx-close-1"), filepath.Join(destRoot, "img.png"))
		secondTask := newFakeReceiveTask(engine.TaskID("rx-close-2"), filepath.Join(destRoot, "img.png"))

		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log: func(event string, _ any) {
				mu.Lock()
				loggedEvents = append(loggedEvents, event)
				mu.Unlock()
			},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				mu.Lock()
				startCalls++
				call := startCalls
				mu.Unlock()
				if call == 1 {
					return firstTask, nil
				}
				secondTask.updateProgress(1000, 100, 0, 100, engine.ContentPathRelay)
				return secondTask, nil
			},
			discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, errors.New("close handle failed")
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-close",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomePaused,
			Value: engine.ReceiveResult{
				Operation:   opID,
				Destination: filepath.Join(destRoot, "img.png"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanRedownload
		})

		if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-close"}); res.Error != nil {
			t.Fatalf("redownload with Discarded+closeErr: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			mu.Lock()
			calls := startCalls
			mu.Unlock()
			return calls == 2 && len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
		})

		secondTask.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomePaused,
			Value: engine.ReceiveResult{
				Operation:   opID,
				Destination: filepath.Join(destRoot, "img.png"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanDiscard
		})
		if res := app.execute(Request{ID: "3", Command: "receive_discard", OperationID: "dl-close"}); res.Error != nil {
			t.Fatalf("discard with Discarded+closeErr: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 0
		})

		mu.Lock()
		settledWithErrCount := 0
		for _, ev := range loggedEvents {
			if ev == "host.receive_discard_settled_with_error" {
				settledWithErrCount++
			}
		}
		mu.Unlock()
		if settledWithErrCount != 2 {
			t.Fatalf("host.receive_discard_settled_with_error count = %d, want 2 (events=%v)", settledWithErrCount, loggedEvents)
		}
	})
}

func TestReceiveRedownloadShareStoppedDuringDiscardClearsOrRetainsOwnershipAccurately(t *testing.T) {
	t.Run("discarded then share stopped clears checkpoint ownership for dismiss", func(t *testing.T) {
		fullURL, _, _ := testReceiveLinks(t)
		destRoot := t.TempDir()
		var shareInstance catalog.ShareInstance
		shareInstance[0] = 0xe8
		var opID receivecontract.OperationID
		opID[0] = 0xe9

		discardStarted := make(chan struct{})
		releaseDiscard := make(chan struct{})
		var (
			mu         sync.Mutex
			startCalls int
		)
		task := newFakeReceiveTask(engine.TaskID("rx-stop-disc"), filepath.Join(destRoot, "folder"))

		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				mu.Lock()
				startCalls++
				mu.Unlock()
				return task, nil
			},
			discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				close(discardStarted)
				<-releaseDiscard
				return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-stop-ok",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		app.mu.Lock()
		app.receives["dl-stop-ok"].shareInstance = shareInstance
		app.mu.Unlock()
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomePaused,
			Value: engine.ReceiveResult{
				Operation:   opID,
				Destination: filepath.Join(destRoot, "folder"),
				Transfer: transfer.JobResult{
					Progress: transfer.ReceiveProgressSnapshot{
						DiscoveredFiles:      2,
						DiscoveredBytes:      10_000,
						PublishedFiles:       1,
						PublishedBytes:       2_000,
						VerifiedBytes:        4_000,
						RestartReusableBytes: 4_000,
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
					},
				},
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanRedownload
		})

		if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-stop-ok"}); res.Error != nil {
			t.Fatalf("redownload: %+v", res.Error)
		}
		<-discardStarted
		app.mu.Lock()
		app.markShareInstanceStoppedLocked(shareInstance)
		app.mu.Unlock()
		close(releaseDiscard)

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 &&
				s.Receives[0].State == ReceiveTransferFailed &&
				s.Receives[0].Continuation == ReceiveContinuationShareStopped
		})
		rx := snap.Receives[0]
		if rx.CanDiscard || !rx.CanDismiss || rx.ReceiveOperationID != "" || rx.RestartReusableBytes != 0 || rx.PublishedBytes != 2_000 || rx.CompletedBytes != 2_000 {
			t.Fatalf("share-stopped view after retired redownload discard = %+v", rx)
		}
		mu.Lock()
		calls := startCalls
		mu.Unlock()
		if calls != 1 {
			t.Fatalf("startReceive calls = %d, want 1", calls)
		}
	})

	t.Run("busy discard error plus share stopped preserves discard ownership", func(t *testing.T) {
		fullURL, _, _ := testReceiveLinks(t)
		destRoot := t.TempDir()
		var shareInstance catalog.ShareInstance
		shareInstance[0] = 0xea
		var opID receivecontract.OperationID
		opID[0] = 0xeb

		discardStarted := make(chan struct{})
		releaseDiscard := make(chan struct{})
		task := newFakeReceiveTask(engine.TaskID("rx-stop-busy"), filepath.Join(destRoot, "folder"))

		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				return task, nil
			},
			discardReceive: func(_ context.Context, _ string, _ receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				close(discardStarted)
				<-releaseDiscard
				return recovery.DiscardReport{}, recovery.ErrBusy
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-stop-busy",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		app.mu.Lock()
		app.receives["dl-stop-busy"].shareInstance = shareInstance
		app.mu.Unlock()
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomePaused,
			Value: engine.ReceiveResult{
				Operation:   opID,
				Destination: filepath.Join(destRoot, "folder"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanRedownload
		})

		if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-stop-busy"}); res.Error != nil {
			t.Fatalf("redownload: %+v", res.Error)
		}
		<-discardStarted
		app.mu.Lock()
		app.markShareInstanceStoppedLocked(shareInstance)
		app.mu.Unlock()
		close(releaseDiscard)

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 &&
				s.Receives[0].State == ReceiveTransferFailed &&
				s.Receives[0].CleanupError != nil &&
				s.Receives[0].CleanupError.Code == receiveDiscardFailedCode
		})
		rx := snap.Receives[0]
		if rx.Error != nil || rx.CleanupScope != receiveCleanupScopeOutput ||
			rx.Continuation != ReceiveContinuationShareStopped || !rx.CanDiscard || rx.CanDismiss || rx.CanRedownload || rx.CanResume ||
			rx.ReceiveOperationID != encodeIdentity(opID[:]) || rx.RestartReusableBytes != 0 {
			t.Fatalf("share-stopped view after failed redownload discard = %+v", rx)
		}
	})

	t.Run("discarded then single-file source changed clears checkpoint ownership", func(t *testing.T) {
		fullURL, _, _ := testReceiveLinks(t)
		destRoot := t.TempDir()
		var shareInstance catalog.ShareInstance
		shareInstance[0] = 0xec
		var opID receivecontract.OperationID
		opID[0] = 0xed

		discardStarted := make(chan struct{})
		releaseDiscard := make(chan struct{})
		var (
			mu         sync.Mutex
			startCalls int
		)
		task := newFakeReceiveTask(engine.TaskID("rx-src-disc"), filepath.Join(destRoot, "video.mp4"))

		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				mu.Lock()
				startCalls++
				mu.Unlock()
				return task, nil
			},
			discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				close(discardStarted)
				<-releaseDiscard
				return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-src-ok",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		app.mu.Lock()
		app.receives["dl-src-ok"].shareInstance = shareInstance
		app.receives["dl-src-ok"].singleFileShare = true
		app.mu.Unlock()
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomePaused,
			Value: engine.ReceiveResult{
				Operation:   opID,
				Destination: filepath.Join(destRoot, "video.mp4"),
				Transfer: transfer.JobResult{
					Progress: transfer.ReceiveProgressSnapshot{
						DiscoveredFiles:      1,
						DiscoveredBytes:      10_000,
						VerifiedBytes:        4_000,
						RestartReusableBytes: 4_000,
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
					},
				},
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanRedownload
		})

		if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-src-ok"}); res.Error != nil {
			t.Fatalf("redownload: %+v", res.Error)
		}
		<-discardStarted
		app.mu.Lock()
		app.markSingleFileSourceChangedLocked(shareInstance, "", "preview")
		app.mu.Unlock()
		close(releaseDiscard)

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 &&
				s.Receives[0].State == ReceiveTransferFailed &&
				s.Receives[0].Continuation == ReceiveContinuationSourceChanged
		})
		rx := snap.Receives[0]
		if rx.CanDiscard || !rx.CanDismiss || rx.ReceiveOperationID != "" || rx.CompletedBytes != 0 || rx.RestartReusableBytes != 0 {
			t.Fatalf("source-changed view after retired redownload discard = %+v", rx)
		}
		mu.Lock()
		calls := startCalls
		mu.Unlock()
		if calls != 1 {
			t.Fatalf("startReceive calls = %d, want 1", calls)
		}
	})
}

func TestMissingJournalStopsReplacementAndKeepsCleanupVisible(t *testing.T) {
	root := t.TempDir()
	id := receivecontract.OperationID{0xe7}
	dir := filepath.Join(root, ".windshare-tmp", encodeIdentity(id[:]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(dir, "attempt-12345678123456781234567812345678.part")
	if err := os.WriteFile(part, []byte("unfinished"), 0o600); err != nil {
		t.Fatal(err)
	}
	newHost := func() *Application {
		app := newApplication("test", dependencies{
			close: func(context.Context) error { return nil }, log: func(string, any) {},
			startReceive: func(context.Context, engine.ReceiveRequest, receiveSessionHandle) (receiveTaskHandle, error) {
				t.Error("started a replacement over unclaimed data")
				return nil, errors.New("unexpected download")
			},
			listRetainedReceives: func(ctx context.Context, path string) (recovery.Snapshot, error) {
				return filesystem.Recovery(filesystem.RecoveryConfig{RootPath: path}).List(ctx)
			},
			discardReceive: func(ctx context.Context, path string, op receivecontract.OperationID, policy receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				return filesystem.Recovery(filesystem.RecoveryConfig{RootPath: path}).Discard(ctx, op, policy)
			},
		})
		app.discoveryRoot = root
		t.Cleanup(func() { _ = app.close() })
		return app
	}
	// Retrying after moving a file is a new click. The same request ID
	// denotes a transport replay and cannot authorize a second deletion.
	sequence := 0
	run := func(app *Application, command, row string) []ReceiveView {
		t.Helper()
		sequence++
		if res := app.execute(Request{ID: strconv.Itoa(sequence), Command: command, OperationID: row}); res.Error != nil {
			t.Fatalf("%s: %+v", command, res.Error)
		}
		app.work.Wait()
		return app.snapshot().Receives
	}
	check := func(rows []ReceiveView, row string) {
		t.Helper()
		if len(rows) != 1 || rows[0].OperationID != row || rows[0].ReceiveOperationID != encodeIdentity(id[:]) ||
			rows[0].DestinationRoot != root || rows[0].Attention != string(recovery.AttentionUnclaimed) ||
			!rows[0].CanDiscard || rows[0].CanResume || rows[0].CanRedownload || rows[0].CanDismiss {
			t.Fatalf("cleanup review lost after settlement: %+v", rows)
		}
		if data, err := os.ReadFile(part); err != nil || string(data) != "unfinished" {
			t.Fatalf("unverified data = %q, %v", data, err)
		}
	}
	app := newHost()
	app.receives["live"] = &receiveTransferRecord{
		id: "live", state: ReceiveTransferPaused, destinationRoot: root, receiveOpID: id,
		retention: engine.ReceiveRetentionCheckpoints, canRetry: true,
	}
	check(run(app, "receive_redownload", "live"), "live")
	check(run(app, "receive_discard", "live"), "live")

	restarted := newHost()
	row := retainedViewID(root, id)
	check(run(restarted, "receive_refresh_retained", ""), row)
	check(run(restarted, "receive_discard", row), row)
	if err := os.Rename(part, filepath.Join(root, "saved")); err != nil {
		t.Fatal(err)
	}
	if rows := run(restarted, "receive_discard", row); len(rows) != 0 {
		t.Fatalf("cleanup survived successful retry: %+v", rows)
	}
}

func TestClassifyReceiveDiscard(t *testing.T) {
	var opID receivecontract.OperationID
	opID[0] = 0xee
	cases := []struct {
		name   string
		report recovery.DiscardReport
		err    error
		want   receiveDiscardOutcome
	}{
		{
			name:   "clean discarded",
			report: recovery.DiscardReport{ID: opID, Status: recovery.Discarded},
			want:   receiveDiscardRetired,
		},
		{
			name:   "discarded with close error",
			report: recovery.DiscardReport{ID: opID, Status: recovery.Discarded},
			err:    errors.New("close failed"),
			want:   receiveDiscardRetired,
		},
		{
			name:   "cleanup pending with os removal error",
			report: recovery.DiscardReport{ID: opID, Status: recovery.DiscardCleanupPending, Attention: recovery.AttentionCleanup},
			err:    errors.New("sharing violation"),
			want:   receiveDiscardIncomplete,
		},
		{
			name:   "needs attention",
			report: recovery.DiscardReport{ID: opID, Status: recovery.DiscardNeedsAttention, Attention: recovery.AttentionOperation},
			want:   receiveDiscardIncomplete,
		},
		{
			name:   "confirmed absent scratch directory",
			report: recovery.DiscardReport{ID: opID, Status: recovery.DiscardAlreadyAbsent},
			want:   receiveDiscardRetired,
		},
		{
			name: "missing component cannot establish task absence",
			err:  fs.ErrNotExist,
			want: receiveDiscardFailed,
		},
		{
			name: "busy operation",
			err:  recovery.ErrBusy,
			want: receiveDiscardFailed,
		},
		{
			name: "busy joined with not exist still fails closed",
			err:  errors.Join(recovery.ErrBusy, fs.ErrNotExist),
			want: receiveDiscardFailed,
		},
		{
			name: "permission denied",
			err:  fs.ErrPermission,
			want: receiveDiscardFailed,
		},
		{
			name: "empty report with nil error is incomplete",
			want: receiveDiscardIncomplete,
		},
		{
			name:   "unknown status is incomplete",
			report: recovery.DiscardReport{ID: opID, Status: recovery.DiscardStatus("unknown")},
			want:   receiveDiscardIncomplete,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyReceiveDiscard(tc.report, tc.err); got != tc.want {
				t.Fatalf("classifyReceiveDiscard(%+v, %v) = %v, want %v", tc.report, tc.err, got, tc.want)
			}
		})
	}
}
