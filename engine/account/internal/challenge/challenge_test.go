package challenge

import (
	"testing"
	"time"
)

func TestEmailLifecycle(t *testing.T) {
	now := time.Unix(100, 0)
	cases := []struct {
		descriptor Descriptor
		want       EmailState
	}{
		{Descriptor{}, NoEmail},
		{Descriptor{Mode: Email, ExpiresAt: 101}, AwaitingDelivery},
		{Descriptor{Mode: Email, ID: "sent", DeliveryRevision: 1, ExpiresAt: 101}, Delivered},
		{Descriptor{Mode: Email, ID: "sent", DeliveryRevision: 1, ExpiresAt: 100}, Expired},
	}
	for _, tc := range cases {
		if d := tc.descriptor; d.EmailState(now) != tc.want || d.HasEmailCode(now) != (tc.want == Delivered) {
			t.Errorf("%+v: want %v", d, tc.want)
		}
	}
}

func TestDeliveryOrderingAndPublication(t *testing.T) {
	sent := Descriptor{Mode: Email, ID: "sent", DeliveryRevision: 2}
	local := sent.DeliveryKey(0)
	retired := sent.DeliveryKey(2)
	if retired.HasDelivery() || !retired.Supersedes(local) {
		t.Fatal("retirement must take precedence over its delivery")
	}
	for _, tc := range []struct {
		stored     DeliveryKey
		supersedes bool
		retain     bool
	}{
		{Descriptor{Mode: Email, ID: "prior", DeliveryRevision: 1}.DeliveryKey(0), true, true},
		{local, false, false},
		// A different ID cannot prove publication or establish a later send.
		{Descriptor{Mode: Email, ID: "other", DeliveryRevision: 2}.DeliveryKey(0), false, true},
		{retired, false, false},
		{Descriptor{Mode: Email, ID: "next", DeliveryRevision: 3}.DeliveryKey(0), false, false},
	} {
		if local.Supersedes(tc.stored) != tc.supersedes || local.RetainOver(tc.stored) != tc.retain {
			t.Errorf("wrong delivery order for %+v", tc)
		}
	}
}

func TestDeliveryCannotAlsoBeWork(t *testing.T) {
	work := Descriptor{Mode: Work, ID: "work", Bits: 4}
	if !work.ValidWork() || work.IsDelivery() {
		t.Fatal("invalid work classification")
	}
	work.DeliveryRevision = 1
	if work.ValidWork() || work.IsDelivery() {
		t.Fatal("accepted a mixed challenge")
	}
}
