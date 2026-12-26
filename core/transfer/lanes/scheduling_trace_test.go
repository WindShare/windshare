package lanes

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer/lanescheduling"
)

func tracedLanes(t *testing.T, source BlockSource) (*Set, *diagnostics.Stream) {
	t.Helper()
	stream, err := diagnostics.NewStream(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	set, err := New(Config{ProtocolSessionID: transferID[protocolsession.ProtocolSessionID](92), Diagnostics: stream.Sink()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(set.Close)
	for i, route := range []Route{RouteDirect, RouteRelay} {
		if err := set.Add(Identity{ID: uint32(i + 1), Epoch: 7}, route, source); err != nil {
			t.Fatal(err)
		}
	}
	return set, stream
}

func TestSchedulingRetainsCreditWaitAcrossReranking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const block = 1 << 20
		const fragment = 65448
		descriptor, _ := benchmarkTransferData(t, block, 1)
		demand := validDemand(t, descriptor, 0)
		set, stream := tracedLanes(t, laneFunction(func(context.Context, Demand) (records.BlockRecord, error) {
			return transferRecord(t, descriptor, 0), nil
		}))
		direct, relay := set.lanes[1], set.lanes[2]
		now := time.Now()
		p := direct.receive.TryReserve(2*fragment, now.Add(-100*time.Millisecond))
		p.Receive(fragment, now.Add(-60*time.Millisecond))
		p.Receive(fragment, now.Add(-40*time.Millisecond))
		p.Close()
		seedDelivery(relay, 4096, 20*time.Millisecond, now.Add(-40*time.Millisecond))
		a := relay.receive.TryReserve(4096, now.Add(-40*time.Millisecond))
		b := relay.receive.TryReserve(4096, now.Add(-40*time.Millisecond))
		a.Complete(now.Add(-20 * time.Millisecond))
		a.Close()
		b.Complete(now)
		b.Close()
		backlog := direct.receive.TryReserve(block, now)
		done := make(chan error, 1)
		go func() {
			_, err := set.Fetch(t.Context(), Request{Demand: demand, Validate: validateTransferRecord(demand)})
			done <- err
		}()
		synctest.Wait()
		time.Sleep(50 * time.Millisecond)
		// Once the spare retires, the final choice alone can't explain why we waited.
		set.Remove(relay.identity)
		set.mu.Lock()
		backlog.Close()
		set.notifyAdmissionChangedLocked()
		set.mu.Unlock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		set.Close()
		stream.Close()
		dispatch, delivery := <-stream.Records(), <-stream.Records()
		if dispatch.Name() != "content_scheduling" || delivery.Name() != "content_delivery" ||
			dispatch.Payload().Get("dispatch_sequence").Uint() != delivery.Payload().Get("dispatch_sequence").Uint() {
			t.Fatalf("missing correlated dispatch/delivery: %v %v", dispatch, delivery)
		}
		payload := dispatch.Payload()
		wait := payload.Get("first_credit_wait")
		if payload.Get("frontier_basis").Present() || payload.Get("ranked_lane_id").Uint() != 1 ||
			wait.Get("lane_id").Uint() != 1 || wait.Get("available_lane_id").Uint() != 2 ||
			wait.Get("ranked_lane_id").Uint() != 2 || wait.Get("available_lane_epoch").Uint() != 7 ||
			wait.Get("frontier_basis").Text() != string(lanescheduling.CompareSpacing) ||
			payload.Get("admission").Get("waited_ms").Uint() != 50 {
			t.Fatalf("lost wait or confused initial and final choices: %v", payload)
		}
	})
}

func TestQueuedRescueReportsOnlyOneWithdrawal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		demand := validDemand(t, transferDescriptor(t, 1), 0)
		set, stream := tracedLanes(t, laneFunction(func(context.Context, Demand) (records.BlockRecord, error) {
			time.Sleep(900 * time.Millisecond)
			return transferRecord(t, demand.Descriptor, 0), nil
		}))
		claimed := false
		_, err := set.Fetch(t.Context(), Request{Demand: demand, Validate: validateTransferRecord(demand),
			Claim: func() (func(), <-chan struct{}, error) {
				if claimed {
					return nil, nil, nil
				}
				claimed = true
				return func() {}, nil, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		set.Close()
		stream.Close()
		var withdrawals, dispatches int
		for rec := range stream.Records() {
			switch rec.Name() {
			case "content_scheduling":
				dispatches++
			case "content_rescue_withdrawn":
				withdrawals++
				p := rec.Payload()
				if p.Get("primary_dispatch_sequence").Uint() != 1 || p.Get("cause").Text() != "primary-won" ||
					p.Get("rescue_trigger").Text() != "bootstrap-overdue" || p.Get("rescue_first_blocker").Text() != "capacity" {
					t.Fatalf("incomplete withdrawal: %v", p)
				}
			}
		}
		if withdrawals != 1 || dispatches != 1 {
			t.Fatalf("withdrawals=%d dispatches=%d", withdrawals, dispatches)
		}
	})
}

func TestUntimedFrontierHasNoTrialDuration(t *testing.T) {
	fields := diagnostics.Fields{}
	recordRanking(fields, Identity{ID: 2}, lanescheduling.FrontierComparison{Basis: lanescheduling.ProtectMeasured})
	if fields["frontier_trial_ms"].Present() || !fields["frontier_current_ms"].Present() {
		t.Fatal("a missing estimate must be distinct from a zero duration")
	}
}
