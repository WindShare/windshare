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
