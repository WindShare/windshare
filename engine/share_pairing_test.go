package engine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/pairing"
	transport "github.com/windshare/windshare/engine/internal/pairing"
	"github.com/windshare/windshare/engine/internal/share"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestPickupEntryFollowsPublishedFrontendEvenWithExplicitRelay(t *testing.T) {
	network := &networkconfig.Config{
		LinkHost: "https://front.example", BackupEntry: "https://backup.example",
		PairingURL: "https://pair.example",
	}
	task := ShareTask{
		pickups:     &transport.Pool{Directory: transport.NewDirectory(network)},
		relayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: "https://relay.example"}}),
	}
	for _, tc := range []struct {
		frontend string
		access   RepeatAccess
	}{
		{network.LinkHost, RepeatWithAccount},
		{network.BackupEntry, RepeatWithAccount},
		{network.LinkHost + "/custom", RepeatByDeployment},
	} {
		task.selection.Frontend = tc.frontend
		entry, err := task.PickupEntry()
		if err != nil || entry.PageURL != tc.frontend+"/p" || entry.RepeatAccess != tc.access {
			t.Fatalf("pickup entry for %s: %+v, %v", tc.frontend, entry, err)
		}
	}
}

type pickupSource struct {
	preparedFacadeShare
	capability link.Link
}

func (p *pickupSource) Capability() link.Link { return p.capability }

func newPickupShare(t *testing.T) (*ShareTask, pairing.Context) {
	t.Helper()
	capability, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{1}, link.ReadSecretBytes),
		bytes.Repeat([]byte{2}, ed25519.PublicKeySize),
		[]string{"https://retired.example"},
	)
	if err != nil {
		t.Fatal(err)
	}
	source := &pickupSource{capability: capability}
	app := newTestEngine(t, Config{Share: ShareDependencies{
		Peers:       func() (SharePeers, error) { return &facadePeers{}, nil },
		Prepare:     func(context.Context, liveshare.SenderConfig) (PreparedShare, error) { return source, nil },
		Relays:      func(context.Context, []ShareRelayCandidate) (ShareRelays, error) { return &facadeRelays{}, nil },
		PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
	}})
	app.networkState.Close()
	policy, err := RequestedShareIdlePolicy(time.Hour, relayprofile.UseExplicit(nil))
	if err != nil {
		t.Fatal(err)
	}
	current, err := app.StartShare(t.Context(), ShareRequest{
		RelayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: "https://relay.example"}}),
		IdlePolicy:  policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(current.StopShare)
	ready, err := current.Ready(t.Context())
	if err != nil || len(ready.Capability.Relays) != 1 || ready.Capability.Relays[0] != "https://relay.example" {
		t.Fatal("link was not projected onto the published relay", err)
	}
	ready.Capability.Relays[0] = "https://mutated.example"
	ready.FrozenCandidates[0].URL = "https://mutated.example"
	slot, err := pairing.ParseSlot("042")
	if err != nil {
		t.Fatal(err)
	}
	binding, err := pairing.NewContext("https://share.example/app/pair", slot)
	if err != nil {
		t.Fatal(err)
	}
	return current, binding
}

type pickupRequest struct {
	attempt  share.PairingAttempt
	proof    []byte
	receiver pairing.DeliveryReceiver
}

func requestPickup(t *testing.T, lease share.PairingLease, binding pairing.Context) pickupRequest {
	t.Helper()
	pA, receiver, err := pairing.StartReceiver(binding, lease.Code())
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Destroy()
	attempt, err := lease.Reserve(pA)
	if err != nil {
		t.Fatal(err)
	}
	pB, err := attempt.ReleaseAnswer()
	if err != nil {
		t.Fatal(err)
	}
	cA, delivery, err := receiver.Initiate(pB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(delivery.Destroy)
	return pickupRequest{attempt, cA, delivery}
}

func preparePickup(t *testing.T, offer share.PairingOffer, binding pairing.Context) share.PairingActivation {
	t.Helper()
	prepared, err := offer.Prepare(binding)
	if err != nil {
		t.Fatal(err)
	}
	return prepared
}

func TestSinglePickupCommitsOneSessionAndRecoversOnlyThatDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		current, binding := newPickupShare(t)
		c := current.controller
		offer, err := c.BeginPairing(share.SinglePickup)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Minute)
		prepared := preparePickup(t, offer, binding)
		time.Sleep(5 * time.Second)
		if status := c.PairingStatus(); status.Phase != share.PairingRegistering || !status.ExpiresAt.IsZero() {
			t.Fatal("local preparation started the pickup window")
		}
		lease, err := prepared.Activate(time.Hour)
		if err != nil || time.Until(c.PairingStatus().ExpiresAt) != 2*time.Minute {
			t.Fatal("registration latency shortened the window", err)
		}
		if _, err := prepared.Activate(time.Hour); !errors.Is(err, pairing.ErrInactive) {
			t.Fatal("duplicate activation restarted the pickup window")
		}
		requests := []pickupRequest{requestPickup(t, lease, binding), requestPickup(t, lease, binding)}
		type result struct {
			request pickupRequest
			payload []byte
			err     error
		}
		start := make(chan struct{})
		results := make(chan result, len(requests))
		for _, request := range requests {
			go func() {
				<-start
				payload, err := request.attempt.Commit(request.proof)
				results <- result{request, payload, err}
			}()
		}
		close(start)
		winner, loser := <-results, <-results
		if winner.err != nil {
			winner, loser = loser, winner
		}
		if winner.err != nil || len(winner.payload) == 0 || !errors.Is(loser.err, pairing.ErrInactive) || loser.payload != nil {
			t.Fatalf("expected a single commit: %v, %v", winner.err, loser.err)
		}
		a := winner.request.attempt
		a.Cancel()
		if status := c.PairingStatus(); status.Phase != share.PairingConsumed || status.Confirmed != 0 || lease.Code() != (pairing.Code{}) {
			t.Fatalf("ambiguous write did not consume offer: %+v", status)
		}
		if _, err := lease.Reserve(nil); !errors.Is(err, pairing.ErrInactive) {
			t.Fatal("consumed offer admitted a new receiver")
		}
		lease.Suspend()
		if lease.RecoveryProof(a) != nil {
			t.Fatal("suspended lease released recovery proof")
		}
		resumed, err := lease.Resume(time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		lease.Suspend()
		if lease.RecoveryProof(a) != nil || resumed.RecoveryProof(loser.request.attempt) != nil {
			t.Fatal("stale connection or losing receiver retained recovery")
		}
		recovery, err := winner.request.receiver.BeginRecovery(resumed.RecoveryProof(a))
		if err != nil {
			t.Fatal(err)
		}
		defer recovery.Destroy()
		req := recovery.Request()
		if resumed.Recover(a, []byte("invalid")) != nil {
			t.Fatal("unauthenticated recovery released ciphertext")
		}
		wire := resumed.Recover(a, req)
		if !bytes.Equal(wire, winner.payload) || resumed.Recover(a, req) != nil {
			t.Fatal("recovery changed the payload or admitted a replay")
		}
		opened, err := recovery.Open(wire)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Destroy()
		ready, err := current.Ready(t.Context())
		if err != nil || ready.FrozenCandidates[0].URL != "https://relay.example" || !opened.Accept(func(got link.Link) bool {
			want, wantErr := ready.Capability.EncodePortable()
			defer clear(want)
			actual, gotErr := got.EncodePortable()
			defer clear(actual)
			return wantErr == nil && gotErr == nil && bytes.Equal(want, actual)
		}) {
			t.Fatal("pickup did not hand off the exact published capability", err)
		}
		receipt := opened.Receipt()
		if resumed.Confirm(a, nil) || !resumed.Confirm(a, receipt) || resumed.Confirm(a, receipt) || resumed.RecoveryProof(a) != nil {
			t.Fatal("receipt was not authenticated and settled exactly once")
		}
		if status := c.PairingStatus(); status.Phase != share.PairingConfirmed || status.Confirmed != 1 {
			t.Fatalf("confirmation missing: %+v", status)
		}
	})
}

func TestReusablePickupDoesNotRenewIdleOrResetFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		current, binding := newPickupShare(t)
		c := current.controller
		offer, err := c.BeginPairing(share.ReusablePickup)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := preparePickup(t, offer, binding).Activate(time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		bad := requestPickup(t, lease, binding)
		bad.proof[0] ^= 1
		if _, err := bad.attempt.Commit(bad.proof); !errors.Is(err, pairing.ErrAuthentication) {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Minute)
		first, second := requestPickup(t, lease, binding), requestPickup(t, lease, binding)
		if _, err := first.attempt.Commit(first.proof); err != nil {
			t.Fatal(err)
		}
		wire, err := second.attempt.Commit(second.proof)
		if err != nil {
			t.Fatal("missing receipt blocked the other pickup", err)
		}
		opened, err := second.receiver.Open(wire)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Destroy()
		if !opened.Accept(func(link.Link) bool { return true }) || !lease.Confirm(second.attempt, opened.Receipt()) {
			t.Fatal("second receiver failed to confirm")
		}
		if status := c.PairingStatus(); status.Phase != share.PairingActive || status.Failures != 1 || status.Confirmed != 1 || !status.ExpiresAt.IsZero() {
			t.Fatalf("unexpected reusable status: %+v", status)
		}
		time.Sleep(time.Minute)
		if status := c.PairingStatus(); status.LastDelivery != share.DeliveryUnconfirmed || status.Confirmed != 1 || lease.RecoveryProof(first.attempt) != nil {
			t.Fatalf("receipt deadline lost a confirmed delivery or retained the cache: %+v", status)
		}
		time.Sleep(29 * time.Minute)
		synctest.Wait()
		if current.State() == TaskRunning {
			t.Fatal("pairing extended share idle lifetime")
		}
		result, err := current.Wait(t.Context())
		if err != nil || result.StopReason != ShareIdleExpired || lease.Code() != (pairing.Code{}) {
			t.Fatal("idle expiry failed to withdraw lease", err)
		}
	})
}

func TestSinglePickupUnconfirmedAtOriginalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		current, binding := newPickupShare(t)
		offer, err := current.controller.BeginPairing(share.SinglePickup)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := preparePickup(t, offer, binding).Activate(time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2*time.Minute - time.Second)
		request := requestPickup(t, lease, binding)
		if _, err := request.attempt.Commit(request.proof); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if lease.RecoveryProof(request.attempt) != nil || current.controller.PairingStatus().Phase != share.PairingUnconfirmed {
			t.Fatal("lost WSP4 extended the original window or reopened the code")
		}
	})
}

func TestShareStopFencesPendingAndAuthenticatedPickupsButKeepsReady(t *testing.T) {
	current, binding := newPickupShare(t)
	c := current.controller
	offer, err := c.BeginPairing(share.ReusablePickup)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := preparePickup(t, offer, binding).Activate(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	first, second := requestPickup(t, lease, binding), requestPickup(t, lease, binding)
	if _, err := first.attempt.Commit(first.proof); err != nil {
		t.Fatal(err)
	}
	current.StopShare()
	if wire, err := second.attempt.Commit(second.proof); wire != nil || !errors.Is(err, pairing.ErrInactive) {
		t.Fatal("stop admitted an in-flight proof")
	}
	if lease.RecoveryProof(first.attempt) != nil || lease.Code() != (pairing.Code{}) {
		t.Fatal("stop retained recovery authority")
	}
	if _, err := c.BeginPairing(share.SinglePickup); !errors.Is(err, pairing.ErrInactive) {
		t.Fatal("stop admitted a new registration")
	}
	if _, err := current.Ready(t.Context()); err != nil {
		t.Fatal("stop erased retained publication", err)
	}
}
