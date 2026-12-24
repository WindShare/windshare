package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

var (
	reconnectShares  = flag.Int("reconnect-shares", 32, "simultaneously disconnected senders")
	reconnectWaves   = flag.Int("reconnect-waves", 10, "paired baseline and reconnect samples")
	reconnectOffline = flag.Duration("reconnect-offline", 0, "time between sender disconnect and release of the reconnect wave")
)

const (
	sourceHeader = "X-Real-IP"
	// Two of each foreground operation fit the six anonymous control slots
	// behind a single NAT, even if every handshake overlaps.
	probesPerOperation = 2
	// Match CONNECTION_ATTEMPTS. Setup and repairs must leave the next burst
	// a full bucket, even when a preceding attempt had no HTTP response.
	attemptRefill = 10 * time.Millisecond
	attemptBurst  = 512
)

// Only the loopback child trusts these synthetic addresses. Keep the real
// admission policy, including source limits, identical in both topologies.
func TestNativeRelayReconnect(t *testing.T) {
	binary := os.Getenv("WINDSHARE_RELAY_BENCH_BINARY")
	if testing.Short() || binary == "" {
		t.Skip("run without -short and set WINDSHARE_RELAY_BENCH_BINARY to a release relay-native binary")
	}
	if *reconnectShares < 1 || *reconnectWaves < 1 {
		t.Fatal("reconnect-shares and reconnect-waves must be positive")
	}
	if *reconnectOffline < 0 || *reconnectOffline >= time.Minute {
		t.Fatal("reconnect-offline must be within the relay's 60s sender grace period")
	}
	t.Setenv("RUST_LOG", "info")
	for _, topology := range []string{"single", "distributed"} {
		t.Run(topology, func(t *testing.T) {
			database := filepath.Join(t.TempDir(), "relay.sqlite")
			config := localConfig(database, "127.0.0.1:0", localNode())
			config["proxy"] = map[string]any{"peers": []string{"127.0.0.1"}, "header": sourceHeader}
			process := startConfigured(binary, database, config)
			t.Cleanup(process.kill)
			relay := reconnectRelay{
				base: strings.TrimSuffix(process.endpoint, v2.WebSocketPath), offline: *reconnectOffline,
				source: netip.MustParseAddr("10.0.0.1"), distributed: topology == "distributed",
			}
			t.Logf("event=reconnect_start topology=%s shares=%d waves=%d offline=%s probes_per_operation=%d",
				topology, *reconnectShares, *reconnectWaves, relay.offline, probesPerOperation)
			relay.exercise(t, *reconnectShares, *reconnectWaves)
			reportReconnectLoad(t, &process.stderr)
		})
	}
}

type reconnectRelay struct {
	base        string
	offline     time.Duration
	distributed bool
	source      netip.Addr
}

func (r *reconnectRelay) dial() relayv2.DialOptions {
	source := r.source
	if r.distributed {
		r.source = r.source.Next()
	}
	return relayv2.DialOptions{Header: http.Header{sourceHeader: {source.String()}}}
}

type reconnectShare struct {
	fixture
	base     string
	dial     relayv2.DialOptions
	sender   *relayv2.SenderConnection
	receiver *relayv2.ReceiverConnection
}

func (r *reconnectRelay) share() *reconnectShare {
	return &reconnectShare{fixture: newFixture(), base: r.base, dial: r.dial()}
}

func (s *reconnectShare) connect(ctx context.Context, mode v2.RegistrationMode) error {
	sender, err := relayv2.DialSender(ctx, s.senderConfig(s.base, mode, s.dial))
	s.sender = sender
	return err
}

func (s *reconnectShare) register(ctx context.Context) error {
	return s.connect(ctx, v2.RegistrationFresh)
}

func (s *reconnectShare) resume(ctx context.Context) error {
	return s.connect(ctx, v2.RegistrationResume)
}

func (s *reconnectShare) stop(ctx context.Context) error {
	result, err := relayv2.Stop(ctx, s.stopConfig(s.base, s.dial))
	if err == nil && result != relayv2.StopRevoked {
		return errors.New("STOP returned no durable receipt")
	}
	return err
}

func (s *reconnectShare) retire(ctx context.Context) error {
	if s.sender != nil {
		// Reusing StopID also covers a lost STOP receipt.
		return s.stop(ctx)
	}
	// A failed REGISTER may have lost its ACK after the relay committed.
	// Only cleanup can accept StopAbsent for this uncertain registration.
	_, err := relayv2.Stop(ctx, s.stopConfig(s.base, s.dial))
	return err
}

func (s *reconnectShare) join(dial relayv2.DialOptions) func(context.Context) error {
	return func(ctx context.Context) error {
		receiver, err := relayv2.DialReceiver(ctx, relayv2.ReceiverConfig{
			RelayBaseURL: s.base, ShareID: s.init.Registration.ShareID, Dial: dial,
		})
		if err != nil {
			return err
		}
		s.receiver = receiver
		if !bytes.Equal(receiver.Descriptor(), s.descriptor) {
			return errors.New("JOIN descriptor mismatch")
		}
		return nil
	}
}

func (r *reconnectRelay) exercise(t *testing.T, count, waves int) {
	background := make([]*reconnectShare, count)
	for i := range background {
		background[i] = r.share()
		prepareReconnect(t, "seed", background[i].register)
	}
	defer disconnectSenders(background)
	baseline, recovery := reconnectResults{}, reconnectResults{}
	defer recovery.report(t, "reconnect")
	defer baseline.report(t, "baseline")
	for wave := 1; wave <= waves; wave++ {
		t.Logf("event=reconnect_wave wave=%d", wave)
		for i, s := range background {
			// Repair only before another baseline. A failed RESUME must
			// never become a fresh share or inflate the measured successes.
			if s.sender == nil {
				prepareReconnect(t, "repair", s.resume)
			}
			select {
			case <-s.sender.Done():
				t.Fatalf("sender %d disconnected before baseline: %v", i, s.sender.Err())
			default:
			}
		}
		r.sample(t, baseline, nil)
		r.sample(t, recovery, background)
	}
}

func disconnectSenders(shares []*reconnectShare) {
	var group sync.WaitGroup
	for _, s := range shares {
		if s.sender != nil {
			group.Go(func() { _ = s.sender.Close() })
		}
	}
	group.Wait()
}

func prepareReconnect(t *testing.T, phase string, call func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), operationTimeout)
	defer cancel()
	if err := call(ctx); err != nil {
		t.Fatalf("phase=%s: %v (check available slots and reconnect-shares)", phase, err)
	}
	time.Sleep(attemptRefill)
}

type reconnectRequest struct {
	operation string
	call      func(context.Context) error
}

func (r *reconnectRelay) sample(t *testing.T, results reconnectResults, background []*reconnectShare) {
	var requests []reconnectRequest
	var foreground []*reconnectShare
	for range probesPerOperation {
		fresh, live, stopping := r.share(), r.share(), r.share()
		prepareReconnect(t, "join_target", live.register)
		prepareReconnect(t, "stop_target", stopping.register)
		foreground = append(foreground, fresh, live, stopping)
		requests = append(requests, reconnectRequest{"REGISTER", fresh.register},
			reconnectRequest{"JOIN", live.join(r.dial())}, reconnectRequest{"STOP", stopping.stop})
	}
	for _, s := range background {
		requests = append(requests, reconnectRequest{"RESUME", s.resume})
	}
	// Spread the probes among the waiters so scheduler order cannot give
	// one operation a consistent head start at the barrier.
	rand.Shuffle(len(requests), func(i, j int) { requests[i], requests[j] = requests[j], requests[i] })
	if len(background) > 0 {
		disconnectSenders(background)
		time.Sleep(r.offline)
	}
	results.run(t, requests)
	time.Sleep(time.Duration(min(len(requests), attemptBurst)) * attemptRefill)
	for _, s := range foreground {
		if s.receiver != nil {
			_ = s.receiver.Close()
		}
		prepareReconnect(t, "cleanup", s.retire)
		if s.sender != nil {
			_ = s.sender.Close()
		}
	}
}
