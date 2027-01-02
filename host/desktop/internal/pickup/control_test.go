package pickup

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/engine"
)

type sender struct {
	entry   engine.PickupEntry
	status  engine.PairingStatus
	failure error
}

func (s *sender) PickupEntry() (engine.PickupEntry, error) { return s.entry, nil }
func (s *sender) PairingStatus() engine.PairingStatus      { return s.status }
func (s *sender) StartPairing(mode engine.PairingMode) (uint64, error) {
	if s.failure != nil {
		return 0, s.failure
	}
	s.status = engine.PairingStatus{Generation: s.status.Generation + 1, Mode: mode, Phase: engine.PairingRegistering}
	return s.status.Generation, nil
}
func (s *sender) PairingCode(generation uint64) (pairing.Code, error) {
	if generation != s.status.Generation || s.status.Phase != engine.PairingActive || s.status.Suspended {
		return pairing.Code{}, ErrInactive
	}
	return pairing.ParseCode("000 002 031")
}
func (s *sender) ClosePairing(generation uint64) {
	if s.status.Generation == generation {
		s.status.Phase = engine.PairingClosed
	}
}

func TestViewTracksOneGenerationWithoutAliasingLaterEvents(t *testing.T) {
	var c Control
	if c.View(nil) != nil {
		t.Fatal("ordinary share should not inspect pickup state")
	}
	s := &sender{entry: engine.PickupEntry{PageURL: "https://example.test/mount/p", RepeatAccess: engine.RepeatByDeployment}}
	in := Input{Action: Open, Mode: Reusable}
	if _, err := c.Execute(s, "a", in); err != nil {
		t.Fatal(err)
	}
	first := c.View(s)
	if first.IdleExpiresAtMS != 0 || first.LastDeliveryAtMS != 0 || first.Mode != Reusable || first.Phase != engine.PairingRegistering {
		t.Fatal("invalid pending projection", first)
	}
	now := time.Now()
	s.status.Phase = engine.PairingActive
	s.status.Confirmed = 3
	s.status.LastDelivery = engine.DeliveryUnconfirmed
	s.status.LastDeliveryAt = now
	s.status.IdleExpiresAt = now.Add(time.Hour)
	if _, err := c.Execute(s, "a", in); err != nil {
		t.Fatal(err)
	}
	live := c.View(s)
	if live.Confirmed != 3 || live.LastDelivery != engine.DeliveryUnconfirmed || live.LastDeliveryAtMS != now.UnixMilli() ||
		live.IdleExpiresAtMS != s.status.IdleExpiresAt.UnixMilli() || live.ExpiresAtMS != 0 || first.Confirmed != 0 {
		t.Fatal("incorrect delivery projection", live)
	}
	read := Input{Action: Read, Generation: live.Generation}
	code, err := c.Execute(s, "b", read)
	data, marshalErr := json.Marshal(code)
	if err != nil || marshalErr != nil || string(data) != `"000002031"` {
		t.Fatal("credential lost leading zeroes")
	}
	s.status.Suspended = true
	if _, err := c.Execute(s, "b", read); !errors.Is(err, ErrInactive) || !c.View(s).Suspended {
		t.Fatal("replay cached a suspended credential")
	}
	if _, err := c.Execute(s, "c", Input{Action: Close, Generation: live.Generation}); err != nil || c.View(s).Phase != engine.PairingClosed {
		t.Fatal("close did not target the current generation", err)
	}
	s.status.Generation++
	if c.View(s) != nil {
		t.Fatal("attached receipt to another generation")
	}
}

func TestRejectedReplacementLeavesCurrentReceiptIntact(t *testing.T) {
	var c Control
	s := &sender{}
	open := Input{Action: Open, Mode: Single}
	if _, err := c.Execute(s, "a", open); err != nil {
		t.Fatal(err)
	}
	s.status.Phase = engine.PairingActive
	for _, in := range []Input{
		{Action: Open, Mode: Reusable, Generation: 1},
		{Action: Open, Mode: "unknown", Generation: 1},
		{Action: Read, Generation: 1, Mode: Single},
		{Action: Close, Generation: 2},
		{Action: Open, Mode: Single},
	} {
		if _, err := c.Execute(s, "bad", in); err == nil {
			t.Fatal("accepted invalid command", in)
		}
	}
	s.failure = errors.New("private cause")
	if _, err := c.Execute(s, "b", Input{Action: Open, Mode: Single, Generation: 1}); err != ErrInactive {
		t.Fatal("local refusal leaked engine details", err)
	}
	if _, err := c.Execute(s, "a", open); err != nil || c.View(s).Phase != engine.PairingActive {
		t.Fatal("refusal replaced the prior receipt", err)
	}
}
