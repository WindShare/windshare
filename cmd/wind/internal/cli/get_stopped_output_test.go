package cli

import (
	"bytes"
	"context"
	"encoding/hex"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/testoutputroot"
	"github.com/windshare/windshare/osfs"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

// Use a new CLI and engine for every invocation: an injected retained
// operation would hide failures before the descriptor has even arrived.
func TestConfirmedStopReopensOnlyMatchingSavedOutput(t *testing.T) {
	sender, factory := newInMemoryGetSender(t)
	original := sender.Capability()
	original.Relays = append(original.Relays, "wss://second.example")
	root := testoutputroot.New(t).RootPath
	inventory := osfs.NewRecoveryAuthority(osfs.RecoveryConfig{RootPath: root})
	var accepted sync.WaitGroup
	t.Cleanup(accepted.Wait)
	run := func(capability link.Link, dial func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error), args ...string) {
		t.Helper()
		encoded, err := capability.URL("https://app.example")
		if err != nil {
			t.Fatal(err)
		}
		stderr := &lockedTestBuffer{}
		app := &App{
			Stdout: &lockedTestBuffer{}, Stderr: stderr, Stdin: strings.NewReader(""),
			receiverRecoveryOptions: engine.ReceiveRecoverySettings{Clock: &getRecoveryClock{}, Jitter: func(d time.Duration) time.Duration { return d }},
			receiverDial:            dial,
		}
		args = append(args, encoded, "-o", root, "--connectivity", "relay-only", "--wait-timeout", "2s")
		if code := app.Run(t.Context(), args); code != ExitNetwork {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
	}
	interrupt := func(args ...string) {
		t.Helper()
		var connected atomic.Bool
		run(original, func(ctx context.Context, req engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
			if !connected.CompareAndSwap(false, true) {
				return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
			}
			sw, rw := newTestFramePipe()
			wire := &dropAfterSendChannel{Channel: sw, closePeer: rw.Close, dropAfterFrames: 4}
			accepted.Go(func() {
				if runtime, err := factory.Accept(ctx, wire); err == nil && runtime != nil {
					<-runtime.Done()
					runtime.Close()
				}
			})
			return &inMemoryReceiveConnection{descriptor: sender.Registration().Descriptor, channel: rw}, nil
		}, args...)
	}
	stopped := func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
		return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
	}
	tasks := func(want int) []osfs.RecoverySummary {
		t.Helper()
		inv, err := inventory.List(t.Context())
		if err != nil || inv.Status() != osfs.RecoveryListReady || len(inv.Summaries()) != want {
			t.Fatalf("inventory: count=%d want=%d status=%v err=%v", len(inv.Summaries()), want, inv.Status(), err)
		}
		return inv.Summaries()
	}
	interrupt("get")
	originalID := tasks(1)[0].OperationID()
	id := hex.EncodeToString(originalID.Bytes())
	reduced := original
	reduced.Relays = original.Relays[:1]
	wrongKey := original
	wrongKey.ReadSecret = bytes.Clone(original.ReadSecret)
	wrongKey.ReadSecret[0] ^= 1
	run(reduced, stopped, "resume", "retry", "--operation", id)
	run(wrongKey, stopped, "resume", "retry", "--operation", id)
	run(original, stopped, "resume", "retry", "--operation", id, "--only", "payload.bin")
	run(original, stopped, "get", "--redownload")
	run(original, func(_ context.Context, req engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
		if strings.Contains(req.RelayBaseURL, "second.example") {
			return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
		}
		return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
	}, "get")
	if tasks(1)[0].OperationID() != originalID {
		t.Fatal("lost original download")
	}

	interrupt("get", "--redownload")
	tasks(2)
	run(original, stopped, "resume", "retry")
	remaining := tasks(1)[0].OperationID()
	if remaining == originalID {
		t.Fatal("automatic retry selected the independent download")
	}
	run(original, stopped, "resume", "retry", "--operation", hex.EncodeToString(remaining.Bytes()))
	tasks(0)
	interrupt("get")
	tasks(1)
	run(original, stopped, "get")
	tasks(0)
}
