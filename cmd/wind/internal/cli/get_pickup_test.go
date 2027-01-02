package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/internal/testoutputroot"
)

const pickupDigits = "002031004"

func TestGetPickupInputsAndWebsite(t *testing.T) {
	const builtin, saved, override = "https://front.example", "https://saved.example/team", "https://other.example/share"
	for _, tc := range []struct {
		name                    string
		args                    []string
		stdin, configured, want string
	}{
		{"digits", []string{"--code", pickupDigits}, "", "", builtin},
		{"pasted groups", []string{"--code", "002", "031", "004"}, "", saved, saved},
		{"copied separators", []string{"--code= 002\u202f031−004 "}, "", saved, saved},
		{"prompt before flag", []string{"--code", "--front-url", override}, "002–031-004\r\n", saved, override},
		{"prompt after options", []string{"--front-url", override, "--code"}, pickupDigits, saved, override},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, stdout, stderr := newSemanticTestApp(strings.NewReader(tc.stdin))
			app.inspectShareConfig = func() (relayconfig.Config, error) {
				if tc.want == override {
					t.Fatal("explicit frontend consulted saved settings")
				}
				return relayconfig.Config{FrontURL: tc.configured}, nil
			}
			app.loadNetwork = func() (*networkconfig.Config, error) {
				if tc.want != builtin {
					t.Fatal("unexpected default selection")
				}
				return &networkconfig.Config{LinkHost: builtin}, nil
			}
			args := append([]string{"--only", "tree/a", "--redownload", "--connectivity", "relay-only"}, tc.args...)
			req, outcome := app.parseReceiveRequest(t.Context(), receiveGet, args)
			pickup, ok := req.source.(pickupSource)
			if outcome != requestParseReady || !ok || pickup.frontend != tc.want || pickup.code.Digits() != pickupDigits ||
				req.admission != engine.ReceiveRedownload || req.connectivity != engine.ConnectivityRelayOnly ||
				len(req.selection.paths) != 1 || req.selection.paths[0] != "tree/a" || stderr.Len() != 0 || stdout.Len() != 0 {
				t.Fatalf("pickup parse outcome %v, unexpected website, credential or options", outcome)
			}
		})
	}
}

func TestGetPickupRejectsAmbiguityBeforeEngineStartup(t *testing.T) {
	for _, args := range [][]string{
		{"get", "--code="}, {"get", "--code", "see " + pickupDigits}, {"get", "--code", pickupDigits + "0"},
		{"get", "--code", "００２０３１００４"}, {"get", "--code", pickupDigits, "--code"},
		{"get", "--code", pickupDigits, "--key="}, {"get", "--code", pickupDigits, validGetTestLink(t)},
		{"get", "--code", pickupDigits, "--front-url="}, {"get", "--code", pickupDigits, "--front-url", "https://host/#" + pickupDigits},
		{"get", validGetTestLink(t), "--front-url", "https://other.example"},
		{"resume", "retry", "--code", pickupDigits},
	} {
		app, out, stderr := newSemanticTestApp(strings.NewReader(pickupDigits))
		app.loadNetwork = func() (*networkconfig.Config, error) { t.Fatal("unexpected network initialization"); return nil, nil }
		if exit := app.Run(t.Context(), args); exit != ExitUsage || out.Len() != 0 || strings.Contains(stderr.String(), pickupDigits) {
			t.Fatalf("invalid pickup exit %d or leaked input", exit)
		}
	}
	app, _, stderr := newSemanticTestApp(nil)
	if exit := app.Run(t.Context(), []string{"get", "--code=" + pickupDigits, "--help"}); exit != ExitOK || strings.Contains(stderr.String(), pickupDigits) {
		t.Fatal("help prompted or disclosed the pickup code")
	}
}

func TestPickupPreflightAndDiscoveryFailures(t *testing.T) {
	var discoveries atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/.well-known/windshare" {
			t.Error("unexpected request")
		}
		discoveries.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer site.Close()
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "missing")
	for _, tc := range []struct {
		path string
		exit int
		hits int32
	}{
		{file, ExitFailure, 0}, {missing, ExitNetwork, 1},
	} {
		app, out, stderr := newSemanticTestApp(nil)
		trace := filepath.Join(t.TempDir(), "trace.ndjson")
		exit := app.Run(t.Context(), []string{"get", "--front-url", site.URL, "--code", pickupDigits, "-o", tc.path, "--trace", trace})
		data, err := os.ReadFile(trace)
		if err != nil || exit != tc.exit || discoveries.Load() != tc.hits || out.Len() != 0 || strings.Contains(stderr.String()+string(data), pickupDigits) {
			t.Fatalf("unexpected pickup outcome or disclosure, exit=%d discoveries=%d trace error=%v", exit, discoveries.Load(), err)
		}
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("pickup created output before authorization")
	}
}

type testPickupClient func(context.Context, engine.PickupRequest) error

func (f testPickupClient) Pickup(ctx context.Context, r engine.PickupRequest) error { return f(ctx, r) }

func TestGetRetainsSinglePickupThroughInitialTimeout(t *testing.T) {
	sender, factory := newInMemoryGetSender(t)
	ctx := t.Context()
	root := testoutputroot.New(t).RootPath
	output := filesystem.FilesystemOutput{RootPath: root, CreateRoot: true}
	clock := &getRecoveryClock{}
	var online atomic.Bool
	var accepted sync.WaitGroup
	t.Cleanup(accepted.Wait)
	app, err := engine.New(engine.Config{Receive: engine.ReceiveDependencies{
		Recovery: engine.ReceiveRecoverySettings{Clock: clock},
		ReceiverDial: func(ctx context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
			if !online.Load() {
				return nil, context.DeadlineExceeded
			}
			tx, rx := newTestFramePipe()
			accepted.Go(func() {
				if runtime, err := factory.Accept(ctx, tx); err == nil && runtime != nil {
					<-runtime.Done()
					runtime.Close()
				}
			})
			return &inMemoryReceiveConnection{descriptor: sender.Registration().Descriptor, channel: rx}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	cli, _, stderr := newSemanticTestApp(strings.NewReader("r\n"))
	req, parsed := cli.parseReceiveRequest(ctx, receiveGet, []string{"--code", pickupDigits, "--front-url", "https://front.example", "--connectivity", "relay-only"})
	if parsed != requestParseReady {
		t.Fatal(parsed)
	}
	policy, acquire := req.source.prepare(req.connectivity)
	calls := 0
	capability, err := acquire(ctx, testPickupClient(func(_ context.Context, request engine.PickupRequest) error {
		calls++
		if request.Code.Digits() != pickupDigits || !request.Accept(sender.Capability().Clone()) {
			return engine.ErrPickupBlocked
		}
		return nil
	}), output)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(capability.ReadSecret)
	if !policy.skipFrontendProbes || !policy.disableCommunity || policy.refreshAfter == nil || <-policy.refreshAfter != networkdirectory.RefreshManual {
		t.Fatal("incorrect direct pickup network policy")
	}
	pause := newReceivePauseCoordinator(func(ctx context.Context, p engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
		if !p.Operation.IsZero() || p.Allows(engine.ReceiveRecoveryDiscard) || !p.Allows(engine.ReceiveRecoveryRetry) || online.Swap(true) {
			return engine.ReceiveRecoveryExit, errors.New("unexpected recovery options or repeated timeout")
		}
		return cli.promptReceiveRecovery(ctx, bufio.NewReader(cli.Stdin), p)
	})
	task, err := app.StartReceive(ctx, engine.ReceiveRequest{Capability: capability, Connectivity: req.connectivity, Output: output, Destination: root, OnPause: receivePauseHandler(pause, true, 0)})
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := cli.newCommandRuntime(commandGet, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	observeReceive(task.Observations(), runtime, pause)
	result, err := task.Wait(ctx)
	if err != nil || result.Outcome != engine.OutcomeSuccess || !online.Load() || calls != 1 || strings.Contains(stderr.String(), pickupDigits) {
		t.Fatalf("retry after pickup failed: %v %v, pickups=%d", err, result.Err, calls)
	}
	if _, err := os.Stat(filepath.Join(root, "payload.bin")); err != nil {
		t.Fatal(err)
	}
}

func TestGetInitialJoinRetryBudget(t *testing.T) {
	p := engine.ReceivePause{Actions: []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryExit}}
	if receivePauseHandler(nil, false, 0) != nil || receivePauseHandler(nil, true, time.Second) != nil {
		t.Fatal("unexpected automatic retry")
	}
	retry := receivePauseHandler(nil, true, 0)
	for _, want := range []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryExit} {
		if got, err := retry(t.Context(), p); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
}

func TestGetPickupCancelledInput(t *testing.T) {
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	app, _, _ := newSemanticTestApp(input)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, outcome := app.parseReceiveRequest(ctx, receiveGet, []string{"--code"}); outcome != requestParseCancelled {
		t.Fatal(outcome)
	}
}

func TestPickupUsesAuthenticatedRouteAndRejectsCancelledAdoption(t *testing.T) {
	output := filesystem.FilesystemOutput{RootPath: testoutputroot.New(t).RootPath, CreateRoot: true}
	for _, cancelBeforeAcceptance := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		route := newSemanticCapability(t)
		route.NodeAliases = []string{"jp1"}
		source := pickupSource{frontend: "https://front.example"}
		source.code, _ = engine.ParsePickupCode(pickupDigits)
		policy, acquire := source.prepare(engine.ConnectivityRelayOnly)
		result, err := acquire(ctx, testPickupClient(func(_ context.Context, request engine.PickupRequest) error {
			select {
			case <-policy.refreshAfter:
				t.Fatal("chose a directory policy before receiving the route")
			default:
			}
			if cancelBeforeAcceptance {
				cancel()
			}
			if !request.Accept(route) {
				return engine.ErrPickupBlocked
			}
			return nil
		}), output)
		cancel()
		mode, started := <-policy.refreshAfter
		if cancelBeforeAcceptance {
			if !errors.Is(err, engine.ErrPickupBlocked) || started || result.ReadSecret != nil {
				t.Fatal("accepted a cancelled pickup")
			}
		} else if err != nil || !started || mode != networkdirectory.RefreshPeriodic {
			t.Fatal("lost directory updates for a relay-only alias")
		}
	}
}

func TestLinkReceiveNeverLoadsPickupPreferences(t *testing.T) {
	app, _, _ := newSemanticTestApp(nil)
	app.inspectShareConfig = func() (relayconfig.Config, error) {
		t.Fatal("ordinary link consulted pickup preferences")
		return relayconfig.Config{}, nil
	}
	app.loadShareConfig = app.inspectShareConfig
	for _, cmd := range []receiveCommand{receiveGet, receiveResumeRetry} {
		req, parsed := app.parseReceiveRequest(t.Context(), cmd, []string{validGetTestLink(t)})
		if parsed != requestParseReady {
			t.Fatal(parsed)
		}
		policy, acquire := req.source.prepare(req.connectivity)
		capability, err := acquire(t.Context(), nil, nil)
		if err != nil || capability.ReadSecret == nil || policy.refreshAfter != nil {
			t.Fatal("link required a pickup client, destination preflight or delayed directory startup")
		}
	}
}
