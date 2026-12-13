package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/testoutputroot"
	"github.com/windshare/windshare/osfs"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type getRecoveryClock struct{ elapsed atomic.Int64 }

func (clock *getRecoveryClock) Now() time.Time { return time.Unix(1, clock.elapsed.Load()) }
func (clock *getRecoveryClock) Wait(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clock.elapsed.Add(int64(delay))
	return nil
}

func TestGetWaitTimeoutRejectsInvalidDuration(t *testing.T) {
	tests := []struct {
		value   string
		wantErr string
	}{
		{value: "-1s", wantErr: "must not be negative"},
		{value: "-10", wantErr: "must not be negative"},
		{value: "-99999999999", wantErr: "must not be negative"},
		{value: "9223372036854775807", wantErr: "exceeds maximum duration"},
		{value: "invalid", wantErr: "must be a duration such as 10s or 1m; a bare integer is seconds"},
	}
	for _, test := range tests {
		errorsOutput := &lockedTestBuffer{}
		app := &App{Stderr: errorsOutput, Stdout: &lockedTestBuffer{}, Stdin: strings.NewReader("")}
		code := app.Run(context.Background(), []string{"get", "unused-link", "--wait-timeout", test.value})
		if code != ExitUsage || !strings.Contains(errorsOutput.String(), test.wantErr) {
			t.Fatalf("%q: exit=%d stderr=%q want substring %q", test.value, code, errorsOutput.String(), test.wantErr)
		}
	}
}

func TestParseWaitTimeoutAcceptsBareSeconds(t *testing.T) {
	const maxSeconds = math.MaxInt64 / int64(time.Second)
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr error
	}{
		{name: "zero", value: "0", want: 0},
		{name: "plus-zero", value: "+0", want: 0},
		{name: "minus-zero", value: "-0", want: 0},
		{name: "leading-zeros", value: "00", want: 0},
		{name: "negative-leading-zeros", value: "-00", want: 0},
		{name: "zero-seconds", value: "0s", want: 0},
		{name: "zero-milliseconds", value: "0ms", want: 0},
		{name: "ten-seconds", value: "10s", want: 10 * time.Second},
		{name: "one-minute", value: "1m", want: time.Minute},
		{name: "composite", value: "2h45m", want: 2*time.Hour + 45*time.Minute},
		{name: "fractional-seconds", value: "0.5s", want: 500 * time.Millisecond},
		{name: "bare-ten", value: "10", want: 10 * time.Second},
		{name: "bare-one", value: "1", want: time.Second},
		{name: "bare-thirty", value: "30", want: 30 * time.Second},
		{name: "bare-leading-zero-decimal", value: "010", want: 10 * time.Second},
		{name: "bare-plus-ten", value: "+10", want: 10 * time.Second},
		{name: "bare-max-seconds", value: "9223372036", want: time.Duration(maxSeconds) * time.Second},
		{name: "negative-duration", value: "-1s", wantErr: errNegativeWaitTimeout},
		{name: "bare-negative", value: "-10", wantErr: errNegativeWaitTimeout},
		{name: "bare-negative-overflow", value: "-99999999999", wantErr: errNegativeWaitTimeout},
		{name: "bare-negative-int64-overflow", value: "-99999999999999999999999", wantErr: errNegativeWaitTimeout},
		{name: "overflow-max-plus-one", value: "9223372037", wantErr: errWaitTimeoutOverflow},
		{name: "overflow-seconds", value: "9223372036854775807", wantErr: errWaitTimeoutOverflow},
		{name: "overflow-int64", value: "99999999999999999999999", wantErr: errWaitTimeoutOverflow},
		{name: "invalid", value: "invalid", wantErr: errInvalidWaitTimeout},
		{name: "uppercase-unit", value: "10S", wantErr: errInvalidWaitTimeout},
		{name: "spaced-unit", value: "10 sec", wantErr: errInvalidWaitTimeout},
		{name: "day-unit", value: "1d", wantErr: errInvalidWaitTimeout},
		{name: "bare-fraction", value: "0.0", wantErr: errInvalidWaitTimeout},
		{name: "hex", value: "0x10", wantErr: errInvalidWaitTimeout},
		{name: "underscore", value: "10_0", wantErr: errInvalidWaitTimeout},
		{name: "scientific", value: "1e3", wantErr: errInvalidWaitTimeout},
		{name: "empty", value: "", wantErr: errInvalidWaitTimeout},
		{name: "sign-only", value: "-", wantErr: errInvalidWaitTimeout},
		{name: "unit-only", value: "s", wantErr: errInvalidWaitTimeout},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseWaitTimeout(test.value)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("parseWaitTimeout(%q) = (%s, %v), want error %v", test.value, got, err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseWaitTimeout(%q): %v", test.value, err)
			}
			if got != test.want {
				t.Fatalf("parseWaitTimeout(%q) = %s, want %s", test.value, got, test.want)
			}
		})
	}
}

func TestGetWaitTimeoutBareSecondsReachLinkValidation(t *testing.T) {
	// A bare integer is seconds, so it must get past flag parsing on both
	// receive commands. An invalid link proves the duration was accepted.
	commands := [][]string{{"get"}, {"resume", "retry"}}
	for _, cmd := range commands {
		for _, value := range []string{"10", "00", "30", "10s"} {
			errorsOutput := &lockedTestBuffer{}
			app := &App{Stderr: errorsOutput, Stdout: &lockedTestBuffer{}, Stdin: strings.NewReader("")}
			args := append(append([]string(nil), cmd...), "unused-link", "--wait-timeout", value)
			code := app.Run(context.Background(), args)
			if code != ExitUsage {
				t.Fatalf("%v %s: exit=%d stderr=%q", cmd, value, code, errorsOutput.String())
			}
			got := errorsOutput.String()
			if !strings.Contains(got, invalidCapabilityDiagnostic) {
				t.Fatalf("%v %s: stderr=%q, want invalid-link diagnostic (duration should already have been accepted)", cmd, value, got)
			}
			if strings.Contains(got, "parse error") {
				t.Fatalf("%v %s: stderr still reports a parse error: %q", cmd, value, got)
			}
		}
	}
}

func TestGetFirstJoinWaitTimeoutAndCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		for _, timeout := range []string{"2s", "2"} {
			t.Run(map[bool]string{false: "deadline", true: "caller"}[canceled]+"/"+timeout, func(t *testing.T) {
				clock := &getRecoveryClock{}
				dials := atomic.Int32{}
				output := testoutputroot.New(t)
				errorsOutput := &lockedTestBuffer{}
				app := &App{
					Stdout: &lockedTestBuffer{}, Stderr: errorsOutput, Stdin: strings.NewReader(""),
					receiverRecoveryOptions: engine.ReceiveRecoverySettings{Clock: clock, Jitter: func(delay time.Duration) time.Duration { return delay }},
					receiverDial: func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
						dials.Add(1)
						return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
					},
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if canceled {
					cancel()
				}
				code := app.Run(ctx, []string{"get", validGetTestLink(t), "-o", output.RootPath, "--wait-timeout", timeout})
				expected := ExitNetwork
				if canceled {
					expected = ExitFailure
				}
				if code != expected {
					t.Fatalf("exit=%d stderr=%s", code, errorsOutput.String())
				}
				if canceled {
					if dials.Load() != 0 {
						t.Fatal("dialed after caller cancellation")
					}
				} else {
					if clock.Now() != time.Unix(3, 0) || dials.Load() < 2 {
						t.Fatal(clock.Now(), dials.Load(), errorsOutput.String())
					}
					if !strings.Contains(errorsOutput.String(), "not currently available") || !strings.Contains(errorsOutput.String(), "original link") {
						t.Fatal(errorsOutput.String())
					}
				}
			})
		}
	}
}

func validGetTestLink(t *testing.T) string {
	t.Helper()
	capability := newSemanticCapability(t, "wss://relay.example")
	encoded, err := capability.URL("https://app.example")
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestGetSessionReplacementPreservesRecoveryFailureEndToEnd(t *testing.T) {
	stages := []struct {
		name              string
		dropAfterFrames   int32
		expectTransferJob bool
		onlyNested        bool
	}{
		// Handshake sends ServerHello (1 frame, preloading the single-page synthetic
		// root); selecting a nested path forces a live child-directory RPC during
		// ResolveOrdinaryOutputShape so closing after frame 1 tests preparation recovery.
		{name: "preparation", dropAfterFrames: 1, expectTransferJob: false, onlyNested: true},
		// Allowing revision open + initial block responses lets TransferJob start, then
		// dropping during content delivery forces mid-transfer replacement.
		{name: "mid-transfer", dropAfterFrames: 4, expectTransferJob: true},
	}
	cases := []struct {
		name         string
		waitTimeout  string
		replaceErr   error
		wantReason   string
		wantFileLine string
		wantAdvance  bool
	}{
		{
			name:         "wait timeout expiry",
			waitTimeout:  "2s",
			replaceErr:   &relayv2.RelayError{Code: v2.ErrorNotFound},
			wantReason:   "The operation timed out.",
			wantFileLine: `"payload.bin": timed out`,
			wantAdvance:  true,
		},
		{
			name:         "relay access denied",
			replaceErr:   &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			wantReason:   "Relay access was denied.",
			wantFileLine: `"payload.bin": transfer failure`,
		},
		{
			name:         "share stopped",
			replaceErr:   &relayv2.RelayError{Code: v2.ErrorStopped},
			wantReason:   "This share has stopped.",
			wantFileLine: `"payload.bin": share stopped`,
		},
	}

	for _, stage := range stages {
		for _, tc := range cases {
			t.Run(stage.name+"/"+tc.name, func(t *testing.T) {
				sender, factory := newInMemoryGetSender(t, stage.onlyNested)
				encoded, err := sender.Capability().URL("https://app.example")
				if err != nil {
					t.Fatal(err)
				}
				clock := &getRecoveryClock{}
				output := testoutputroot.New(t)
				errorsOutput := &lockedTestBuffer{}
				var dials atomic.Int32
				var accepted sync.WaitGroup
				t.Cleanup(accepted.Wait)

				app := &App{
					Stdout: &lockedTestBuffer{}, Stderr: errorsOutput, Stdin: strings.NewReader(""),
					receiverRecoveryOptions: engine.ReceiveRecoverySettings{
						Clock:  clock,
						Jitter: func(delay time.Duration) time.Duration { return delay },
					},
					receiverDial: func(ctx context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
						if dials.Add(1) > 1 {
							return nil, tc.replaceErr
						}
						senderWire, receiverWire := newTestFramePipe()
						dropWire := &dropAfterSendChannel{
							Channel:         senderWire,
							closePeer:       receiverWire.Close,
							dropAfterFrames: stage.dropAfterFrames,
						}
						accepted.Go(func() {
							if runtime, acceptErr := factory.Accept(ctx, dropWire); acceptErr == nil && runtime != nil {
								<-runtime.Done()
								runtime.Close()
							}
						})
						return &inMemoryReceiveConnection{
							descriptor: sender.Registration().Descriptor,
							channel:    receiverWire,
						}, nil
					},
				}

				args := []string{"get", encoded, "-o", output.RootPath, "--connectivity", "relay-only"}
				if stage.onlyNested {
					args = append(args, "--only", "bundle/payload.bin")
				}
				if tc.waitTimeout != "" {
					args = append(args, "--wait-timeout", tc.waitTimeout)
				}
				code := app.Run(t.Context(), args)
				if code != ExitNetwork {
					t.Fatalf("exit=%d want=%d stderr=%q", code, ExitNetwork, errorsOutput.String())
				}
				if dials.Load() < 2 {
					t.Fatalf("dials=%d, expected replacement dial attempt; stderr=%q", dials.Load(), errorsOutput.String())
				}
				got := errorsOutput.String()
				if stage.expectTransferJob {
					if !strings.Contains(got, "Reason: "+tc.wantReason) {
						t.Fatalf("mid-transfer stderr = %q, want transfer result reason %q", got, tc.wantReason)
					}
					if !strings.Contains(got, tc.wantFileLine) {
						t.Fatalf("mid-transfer stderr = %q, want file line %q", got, tc.wantFileLine)
					}
					if strings.Contains(got, "transfer or output failure") || strings.Contains(got, outputFailureFileReason) {
						t.Fatalf("mid-transfer stderr = %q, unexpectedly blamed local output", got)
					}
				} else {
					if !strings.Contains(got, "Error: "+tc.wantReason) {
						t.Fatalf("preparation stderr = %q, want command error %q", got, tc.wantReason)
					}
				}
				if strings.Contains(got, "The transfer session failed.") {
					t.Fatalf("replacement failure collapsed into generic session_failed: %q", got)
				}
				if tc.wantAdvance && clock.Now() != time.Unix(3, 0) {
					t.Fatalf("clock = %v, want 2s elapsed", clock.Now())
				}
			})
		}
	}
}

func newInMemoryGetSender(t *testing.T, nested ...bool) (*liveshare.PreparedSender, *sendersession.Factory) {
	t.Helper()
	pool, err := content.NewHandlePool(content.DefaultHandlePoolConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := pool.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	root := t.TempDir()
	sharedPath := filepath.Join(root, "payload.bin")
	filePath := sharedPath
	if len(nested) > 0 && nested[0] {
		sharedPath = filepath.Join(root, "bundle")
		if err := os.MkdirAll(sharedPath, 0o700); err != nil {
			t.Fatal(err)
		}
		filePath = filepath.Join(sharedPath, "payload.bin")
	}
	payload := bytes.Repeat([]byte("windshare-replacement-failure-test-"), 2000)
	if err := os.WriteFile(filePath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	catalogBudget, err := catalog.NewBudgetAccount("cli-test", catalog.DefaultProcessBudgetLimits())
	if err != nil {
		t.Fatal(err)
	}
	cacheBudget, err := contentflow.NewProcessCacheBudget(uint64(16) << 20)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := liveshare.PrepareSender(t.Context(), liveshare.SenderConfig{
		Relays:           []string{"wss://relay.example"},
		ChunkSize:        catalog.MinChunkSize,
		RevisionCapacity: pool,
		CatalogBudget:    catalogBudget,
		CacheBudget:      cacheBudget,
		Source: liveshare.FileSourceFactoryFunc(func(ctx context.Context, src liveshare.FileSourceContext) (liveshare.FileSource, error) {
			return osfs.NewSelectedFileSource(ctx, osfs.SelectedCatalogSourceConfig{
				Paths:         []string{sharedPath},
				SyntheticRoot: src.SyntheticRoot,
				Identities:    osfs.CatalogIdentitySourceFunc(src.NewIdentity),
			})
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := prepared.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	factory, err := prepared.NewRuntimeFactory(liveshare.RuntimeFactoryConfig{
		TerminalConnectivity: noopSenderTerminal{},
		PeerHandlers: sendersession.PeerHandlerFactoryFunc(func(sendersession.PeerSession) (sendersession.PeerHandler, error) {
			return noopSenderPeer{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	return prepared, factory
}

type noopSenderTerminal struct{}

func (noopSenderTerminal) StopRecovery()                 {}
func (noopSenderTerminal) Cleanup(context.Context) error { return nil }
func (noopSenderTerminal) Stop(context.Context) error    { return nil }

type noopSenderPeer struct{}

func (noopSenderPeer) HandleMessage(context.Context, protocolsession.Operation, protocolsession.Message) error {
	return nil
}
func (noopSenderPeer) Cancel(context.Context, protocolsession.Operation) error {
	return nil
}
func (noopSenderPeer) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}
func (noopSenderPeer) Run(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
func (noopSenderPeer) Close()                        {}

type testFramePipe struct {
	mu     sync.Mutex
	closed bool
	done   chan struct{}
	inbox  [2]chan framechannel.Frame
}

type testFrameEndpoint struct {
	pipe  *testFramePipe
	index int
}

func newTestFramePipe() (*testFrameEndpoint, *testFrameEndpoint) {
	pipe := &testFramePipe{
		done:  make(chan struct{}),
		inbox: [2]chan framechannel.Frame{make(chan framechannel.Frame, 256), make(chan framechannel.Frame, 256)},
	}
	return &testFrameEndpoint{pipe: pipe, index: 0}, &testFrameEndpoint{pipe: pipe, index: 1}
}

func (ep *testFrameEndpoint) Send(ctx context.Context, frame framechannel.Frame) error {
	ep.pipe.mu.Lock()
	defer ep.pipe.mu.Unlock()
	if ep.pipe.closed {
		return framechannel.RetireSend(io.ErrClosedPipe)
	}
	select {
	case <-ctx.Done():
		return framechannel.RejectSend(ctx.Err())
	case ep.pipe.inbox[1-ep.index] <- bytes.Clone(frame):
		return nil
	}
}

func (ep *testFrameEndpoint) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return ep.Send(ctx, frame)
}

func (ep *testFrameEndpoint) Recv() <-chan framechannel.Frame { return ep.pipe.inbox[ep.index] }

func (ep *testFrameEndpoint) State() framechannel.ChannelState {
	ep.pipe.mu.Lock()
	defer ep.pipe.mu.Unlock()
	if ep.pipe.closed {
		return framechannel.Closed
	}
	return framechannel.Open
}

func (ep *testFrameEndpoint) Close() error {
	ep.pipe.mu.Lock()
	defer ep.pipe.mu.Unlock()
	if !ep.pipe.closed {
		ep.pipe.closed = true
		close(ep.pipe.done)
		close(ep.pipe.inbox[0])
		close(ep.pipe.inbox[1])
	}
	return nil
}

type dropAfterSendChannel struct {
	framechannel.Channel
	closePeer       func() error
	dropAfterFrames int32
	sent            atomic.Int32
}

func (ch *dropAfterSendChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	if ch.sent.Add(1) > ch.dropAfterFrames {
		_ = ch.closePeer()
		return framechannel.RetireSend(io.ErrClosedPipe)
	}
	return ch.Channel.Send(ctx, frame)
}

type inMemoryReceiveConnection struct {
	descriptor []byte
	channel    *testFrameEndpoint
}

func (c *inMemoryReceiveConnection) Descriptor() []byte                    { return c.descriptor }
func (c *inMemoryReceiveConnection) Channel() protocolsession.FrameChannel { return c.channel }
func (c *inMemoryReceiveConnection) Done() <-chan struct{}                 { return c.channel.pipe.done }
func (c *inMemoryReceiveConnection) Err() error                            { return nil }
func (c *inMemoryReceiveConnection) Close() error                          { return c.channel.Close() }

func TestGetDescriptorAuthSeparatesInitialKeyMismatchFromPostAuthReplacement(t *testing.T) {
	t.Run("initial join mistyped split key exits usage with invalid capability", func(t *testing.T) {
		sender, _ := newInMemoryGetSender(t)
		mistyped := sender.Capability()
		mistyped.ReadSecret = bytes.Clone(mistyped.ReadSecret)
		mistyped.ReadSecret[0] ^= 0xff
		bare, badKey, err := mistyped.SplitURL("https://app.example")
		if err != nil {
			t.Fatal(err)
		}
		output := testoutputroot.New(t)
		errorsOutput := &lockedTestBuffer{}
		app := &App{
			Stdout: &lockedTestBuffer{}, Stderr: errorsOutput, Stdin: strings.NewReader(""),
			receiverDial: func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
				_, receiverWire := newTestFramePipe()
				return &inMemoryReceiveConnection{
					descriptor: sender.Registration().Descriptor,
					channel:    receiverWire,
				}, nil
			},
		}
		code := app.Run(t.Context(), []string{"get", bare, "--key", badKey, "-o", output.RootPath, "--connectivity", "relay-only"})
		got := errorsOutput.String()
		if code != ExitUsage || !strings.Contains(got, "Error: The share link or key is invalid.") ||
			strings.Contains(got, "Relay recovery needs attention") ||
			strings.Contains(got, "The transfer session failed.") {
			t.Fatalf("initial mismatch exit=%d want=%d stderr=%q", code, ExitUsage, got)
		}
	})

	t.Run("mid-transfer replacement corrupted descriptor stays retryable session failure", func(t *testing.T) {
		sender, factory := newInMemoryGetSender(t)
		encoded, err := sender.Capability().URL("https://app.example")
		if err != nil {
			t.Fatal(err)
		}
		corrupted := bytes.Clone(sender.Registration().Descriptor)
		// Flip a byte inside the ciphertext/tag region (past the 8B header + 12B nonce)
		// so envelope parsing succeeds and AES-GCM authentication fails.
		corrupted[24] ^= 0xff

		clock := &getRecoveryClock{}
		output := testoutputroot.New(t)
		errorsOutput := &lockedTestBuffer{}
		var dials atomic.Int32
		var accepted sync.WaitGroup
		t.Cleanup(accepted.Wait)

		app := &App{
			Stdout: &lockedTestBuffer{}, Stderr: errorsOutput, Stdin: strings.NewReader(""),
			receiverRecoveryOptions: engine.ReceiveRecoverySettings{
				Clock:  clock,
				Jitter: func(delay time.Duration) time.Duration { return delay },
			},
			receiverDial: func(ctx context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
				if dials.Add(1) > 1 {
					_, receiverWire := newTestFramePipe()
					return &inMemoryReceiveConnection{descriptor: corrupted, channel: receiverWire}, nil
				}
				senderWire, receiverWire := newTestFramePipe()
				dropWire := &dropAfterSendChannel{
					Channel:         senderWire,
					closePeer:       receiverWire.Close,
					dropAfterFrames: 4,
				}
				accepted.Go(func() {
					if runtime, acceptErr := factory.Accept(ctx, dropWire); acceptErr == nil && runtime != nil {
						<-runtime.Done()
						runtime.Close()
					}
				})
				return &inMemoryReceiveConnection{
					descriptor: sender.Registration().Descriptor,
					channel:    receiverWire,
				}, nil
			},
		}

		code := app.Run(t.Context(), []string{"get", encoded, "-o", output.RootPath, "--connectivity", "relay-only"})
		got := errorsOutput.String()
		if code != ExitNetwork || dials.Load() != 2 ||
			!strings.Contains(got, "Reason: The transfer session failed.") ||
			!strings.Contains(got, "Retry with wind resume retry") ||
			strings.Contains(got, "The share link or key is invalid.") {
			t.Fatalf("replacement corrupted descriptor exit=%d dials=%d stderr=%q", code, dials.Load(), got)
		}
	})
}

// A relay that accepts TCP but never answers (or a sender that never answers its
// relay) leaves the first join attempt pending until the wait expires, so no
// per-route diagnosis exists. The command error must still say what to check.
func TestReceiveFirstJoinUnansweredWaitExpiryExplainsWaitTimeout(t *testing.T) {
	for _, command := range [][]string{{"get"}, {"resume", "retry"}} {
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			// resume retry never creates -o, so give both commands an existing directory.
			outputDir := t.TempDir()
			errorsOutput := &lockedTestBuffer{}
			var dials atomic.Int32
			app := &App{
				Stdout: &lockedTestBuffer{}, Stderr: errorsOutput, Stdin: strings.NewReader(""),
				receiverRecoveryOptions: engine.ReceiveRecoverySettings{
					TimeoutContext: func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
						return context.WithTimeout(ctx, 20*time.Millisecond)
					},
				},
				receiverDial: func(ctx context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
					dials.Add(1)
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}
			args := append(append([]string(nil), command...), validGetTestLink(t), "-o", outputDir, "--wait-timeout", "2s")
			code := app.Run(t.Context(), args)
			if code != ExitNetwork {
				t.Fatalf("exit=%d stderr=%q", code, errorsOutput.String())
			}
			if dials.Load() == 0 {
				t.Fatal("receiver never dialed")
			}
			want := "Error: The operation timed out. The relay or the sender did not answer in time. " +
				"Check that the sender is still sharing and the relay is reachable, then retry; " +
				"on a slow network, allow more time with --wait-timeout <duration>."
			if got := errorsOutput.String(); !strings.Contains(got, want) {
				t.Fatalf("stderr = %q, want %q", got, want)
			}
		})
	}
}
