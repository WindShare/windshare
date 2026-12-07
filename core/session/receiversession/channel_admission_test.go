package receiversession

import (
	"context"
	"errors"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/sendersession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"sync/atomic"
	"testing"
	"time"
)

type provisionalTestChannel struct {
	protocolsession.FrameChannel
	confirmations atomic.Int32
	failure       error
}

func (channel *provisionalTestChannel) ConfirmAdmission(context.Context) error {
	channel.confirmations.Add(1)
	return channel.failure
}

func TestProvisionalTransportRequiresAuthenticatedSessionAdmission(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "confirmed", true: "confirmation failed"}[fail], func(t *testing.T) {
			fixture := newVerticalFixture(t)
			base, peer := newMemoryChannelPair()
			defer base.Close()
			defer peer.Close()
			channel := &provisionalTestChannel{FrameChannel: base}
			if fail {
				channel.failure = errors.New("provisional slot expired")
			}
			type admissionResult struct {
				admission sendersession.ChannelAdmission
				err       error
			}
			result := make(chan admissionResult, 1)
			go func() {
				admission, err := fixture.senderFactory.AdmitChannel(t.Context(), channel)
				result <- admissionResult{admission: admission, err: err}
			}()
			receiver, err := fixture.receiverFactory.Connect(t.Context(), peer, transferlanes.RouteRelay)
			if receiver != nil {
				defer receiver.Close()
			}
			if !fail && err != nil {
				t.Fatal(err)
			}
			accepted := <-result
			if accepted.admission.Session != nil {
				defer accepted.admission.Session.Close()
			}
			err = accepted.err
			if !errors.Is(err, channel.failure) {
				t.Fatalf("admission error = %v, want %v", err, channel.failure)
			}
			if channel.confirmations.Load() != 1 {
				t.Fatal("authenticated admission did not confirm transport once")
			}
		})
	}
	t.Run("invalid proof never confirms", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()
		channel := &provisionalTestChannel{FrameChannel: base}
		if err := peer.Send(t.Context(), []byte("arbitrary traffic")); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.senderFactory.AdmitChannel(t.Context(), channel); !errors.Is(err, session.ErrHandshake) {
			t.Fatal(err)
		}
		if channel.confirmations.Load() != 0 {
			t.Fatal("untrusted bytes retained provisional transport")
		}
	})
}

func TestProvisionalTransportLaneConfirmationAndRollback(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "confirmed", true: "confirmation failed"}[fail], func(t *testing.T) {
			fixture := newVerticalFixture(t)
			sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
			defer sender.Close()
			defer receiver.Close()
			grant := mustRequestLane(t, receiver)
			hello := laneHelloForGrant(t, receiver, grant)
			base, peer := newMemoryChannelPair()
			defer base.Close()
			defer peer.Close()
			channel := &provisionalTestChannel{FrameChannel: base}
			if fail {
				channel.failure = errors.New("lane slot expired")
			}
			if err := peer.Send(t.Context(), hello); err != nil {
				t.Fatal(err)
			}
			admission, err := fixture.senderFactory.AdmitChannel(t.Context(), channel)
			if !errors.Is(err, channel.failure) {
				t.Fatal(err)
			}
			if channel.confirmations.Load() != 1 {
				t.Fatal("nested candidate ownership lost confirmation capability")
			}
			want := 2
			if fail {
				want = 1
			} else if admission.Kind != sendersession.ChannelAttachedLane {
				t.Fatal(admission.Kind)
			}
			if sender.AttachedLanes() != want {
				t.Fatalf("lane count = %d, want %d", sender.AttachedLanes(), want)
			}
		})
	}
}

type pressureRelayTestChannel struct {
	protocolsession.FrameChannel
	wait      time.Duration
	clearance chan struct{}
}

func (c *pressureRelayTestChannel) CapacityWait() time.Duration        { return c.wait }
func (c *pressureRelayTestChannel) CapacityCleared() bool              { return false }
func (c *pressureRelayTestChannel) CapacityClearance() <-chan struct{} { return c.clearance }

func TestAttachedSecondaryRelayLanePreservesCapacityPressure(t *testing.T) {
	fixture := newVerticalFixture(t)
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
	defer sender.Close()
	defer receiver.Close()

	grant := mustRequestLane(t, receiver)
	senderBase, receiverBase := newMemoryChannelPair()
	defer senderBase.Close()
	defer receiverBase.Close()

	clearance := make(chan struct{})
	receiverChannel := &pressureRelayTestChannel{
		FrameChannel: receiverBase,
		wait:         15 * time.Second,
		clearance:    clearance,
	}

	admitErr := make(chan error, 1)
	go func() {
		_, err := fixture.senderFactory.AdmitChannel(t.Context(), senderBase)
		admitErr <- err
	}()
	settlement, err := receiver.AttachLane(t.Context(), grant, receiverChannel, transferlanes.RouteRelay)
	if err != nil || settlement.LaneInstallation != LaneInstalled {
		t.Fatalf("AttachLane = (%+v, %v), want installed", settlement, err)
	}
	if err := <-admitErr; err != nil {
		t.Fatalf("sender AdmitChannel: %v", err)
	}

	classified := receiver.core.ClassifyLaneWait(settlement.Lane, contentflow.ErrBlockResponseInactivity)
	wait, ok := errors.AsType[*framechannel.BandwidthWaitError](classified)
	if !ok {
		t.Fatalf("ClassifyLaneWait on secondary attached lane = %T (%v), want *BandwidthWaitError", classified, classified)
	}
	if wait.RetryAfter != 15*time.Second || wait.Pressure != receiverChannel {
		t.Fatalf("wait = (retry=%v, pressure=%#v), want (15s, receiverChannel)", wait.RetryAfter, wait.Pressure)
	}
	if wait.Pressure.CapacityClearance() != clearance {
		t.Fatal("secondary attached relay lane lost CapacityClearance signal")
	}
}
