package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestSharePickupDiscoveryFollowsLinkPublication(t *testing.T) {
	for _, test := range []struct {
		name                  string
		cancelDuringDiscovery bool
	}{
		{"unsupported frontend", false},
		{"stop while opening", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), cliShareCancellationTimeout)
			defer cancel()
			var requests atomic.Int32
			var stdout lockedTestBuffer
			frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if !strings.Contains(stdout.String(), "\nKey: ") {
					t.Error("pickup discovery preceded split link publication")
				}
				if test.cancelDuringDiscovery {
					cancel()
					<-r.Context().Done()
					return
				}
				http.NotFound(w, r)
			}))
			defer frontend.Close()
			relays := &cliShareRelays{stopped: make(chan struct{}), cleanupRelease: make(chan struct{})}
			close(relays.cleanupRelease)
			// Observe the warning while the share is still serving. Startup
			// notices and the final stop summary are separate events.
			var warned atomic.Bool
			stderr := &cancelOnWriteBuffer{buf: &bytes.Buffer{}, cancel: func() {
				if requests.Load() == 0 {
					return
				}
				select {
				case <-relays.stopped:
				default:
					warned.Store(true)
					cancel()
				}
			}}
			app := &App{
				Stdout: &stdout, Stderr: stderr,
				engineConfig: engine.Config{Share: engine.ShareDependencies{
					Relays:      func(context.Context, []relayprofile.Registration) (engine.ShareRelays, error) { return relays, nil },
					PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
				}},
			}
			t.Cleanup(app.closeTerminalOutput)
			exit := app.Run(ctx, []string{"share", t.TempDir(), "--split-key", "--code", "--front-url", frontend.URL, "--relay", relays.ReadyRelayURL()})
			if exit != ExitOK || !errors.Is(ctx.Err(), context.Canceled) || requests.Load() != 1 {
				t.Fatalf("exit=%d context=%v discovery=%d", exit, ctx.Err(), requests.Load())
			}
			if strings.Count(stdout.String(), "\n") != 2 || warned.Load() == test.cancelDuringDiscovery {
				t.Fatal("missing warning, spurious cancellation warning or extra credential output")
			}
		})
	}
}

type pickupFixture struct {
	status engine.PairingStatus
	code   pairing.Code
	reads  int
	closed uint64
}

func (f *pickupFixture) PairingStatus() engine.PairingStatus { return f.status }
func (f *pickupFixture) PairingCode(generation uint64) (pairing.Code, error) {
	f.reads++
	if generation != f.status.Generation || f.status.Suspended || f.status.Phase != engine.PairingActive {
		return pairing.Code{}, pairing.ErrInactive
	}
	return f.code, nil
}
func (*pickupFixture) PickupURL() (string, error)       { return "https://front.example/mount/p", nil }
func (f *pickupFixture) ClosePairing(generation uint64) { f.closed = generation }

func TestPickupPublicationTracksOnlyItsOwnLiveOffer(t *testing.T) {
	if requestPickup(t.Context(), nil, 0) != nil {
		t.Fatal("ordinary share started a pickup request")
	}
	code, err := pairing.ParseCode("002 006 009")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []engine.PairingMode{engine.SinglePickup, engine.ReusablePickup} {
		var stderr bytes.Buffer
		app := &App{Stderr: &stderr}
		t.Cleanup(app.closeTerminalOutput)
		tracePath := filepath.Join(t.TempDir(), "share.ndjson")
		runtime, err := app.newCommandRuntime(commandShare, testExactTraceOptions(tracePath))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(runtime.Close)
		offer := &pickupFixture{status: engine.PairingStatus{
			Generation: 4, Phase: engine.PairingActive, Mode: mode, Suspended: true,
		}, code: code}
		const expiry = "14:36:19"
		if mode == engine.SinglePickup {
			offer.status.ExpiresAt = time.Date(2027, 1, 2, 14, 36, 19, 0, time.Local)
		}
		publication := pickupPublication{generation: offer.status.Generation}
		writer := &sharePublicationWriter{}
		refresh := func() { publication.refresh(offer, writer, runtime) }
		refresh()
		if writer.calls != 0 || offer.reads != 0 {
			t.Fatal("requested suspended credential")
		}
		offer.status.Suspended = false
		refresh()
		offer.status.Suspended = true
		refresh()
		offer.status.Suspended = false
		refresh()
		output := string(writer.payload)
		if writer.calls != 1 || offer.reads != 1 || !strings.Contains(output, "/mount/p\n") ||
			!strings.Contains(output, code.Display()) || strings.Contains(output, expiry) != (mode == engine.SinglePickup) {
			t.Fatal("pickup must publish once, with its own frontend, grouped digits and actual deadline")
		}
		if mode == engine.SinglePickup {
			offer.status.Phase = engine.PairingConsumed
			refresh()
			offer.status.Phase = engine.PairingConfirmed
		}
		offer.status.Confirmed++
		offer.status.LastDelivery = engine.DeliveryConfirmed
		offer.status.LastDeliveryAt = time.Now()
		before := stderr.Len()
		refresh()
		after := stderr.Len()
		offer.status.Generation++
		offer.status.Phase = engine.PairingActive
		refresh()
		if before == after || stderr.Len() != after || writer.calls != 1 || offer.reads != 1 || offer.closed != 0 {
			t.Fatal("missed receipt or touched a replacement credential")
		}
		runtime.Close()
		trace, err := os.ReadFile(tracePath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Count(trace, []byte(`"pickup_publication"`)) != 1 {
			t.Fatal("expected one publication milestone across reconnects")
		}
		for _, secret := range []string{code.Digits(), code.Display()} {
			if strings.Contains(stderr.String(), secret) || bytes.Contains(trace, []byte(secret)) {
				t.Fatal("pickup credential escaped stdout")
			}
		}
	}
}

func TestPickupWriteFailureWithdrawsOnlyTheAffectedGeneration(t *testing.T) {
	for _, writer := range []io.Writer{shareShortWriter{}, shareFailedWriter{}} {
		var stderr bytes.Buffer
		app := &App{Stderr: &stderr}
		t.Cleanup(app.closeTerminalOutput)
		runtime, err := app.newCommandRuntime(commandShare, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(runtime.Close)
		offer := &pickupFixture{status: engine.PairingStatus{Generation: 7, Mode: engine.ReusablePickup, Phase: engine.PairingActive}}
		offer.code, err = pairing.ParseCode("042 193 605")
		if err != nil {
			t.Fatal(err)
		}
		publication := pickupPublication{generation: offer.status.Generation}
		publication.refresh(offer, writer, runtime)
		if offer.closed != offer.status.Generation || publication.generation != 0 || stderr.Len() == 0 ||
			strings.Contains(stderr.String(), "canary") || strings.Contains(stderr.String(), offer.code.Display()) {
			t.Fatal("failed pickup publication was not safely withdrawn")
		}
	}
}
