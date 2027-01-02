package desktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/host/desktop/internal/pickup"
)

type testPickup struct {
	task   *fakeShare
	status engine.PairingStatus
	entry  engine.PickupEntry
	code   pairing.Code
}

func (p *testPickup) PickupEntry() (engine.PickupEntry, error) { return p.entry, nil }
func (p *testPickup) StartPairing(mode engine.PairingMode) (uint64, error) {
	p.task.mu.Lock()
	defer p.task.mu.Unlock()
	p.status = engine.PairingStatus{Generation: p.status.Generation + 1, Phase: engine.PairingRegistering, Mode: mode}
	p.task.signal()
	return p.status.Generation, nil
}
func (p *testPickup) PairingStatus() engine.PairingStatus {
	p.task.mu.Lock()
	defer p.task.mu.Unlock()
	return p.status
}
func (p *testPickup) PairingCode(generation uint64) (pairing.Code, error) {
	s := p.PairingStatus()
	if generation != s.Generation || s.Phase != engine.PairingActive || s.Suspended {
		return pairing.Code{}, errors.New("private failure")
	}
	return p.code, nil
}
func (p *testPickup) ClosePairing(generation uint64) {
	p.task.mu.Lock()
	defer p.task.mu.Unlock()
	if generation == p.status.Generation {
		p.status.Phase = engine.PairingClosed
		p.task.signal()
	}
}

func pickupFixture(t *testing.T, reusable bool) (*Application, *testPickup) {
	t.Helper()
	a, task, _ := fixture(t)
	code, err := pairing.ParseCode("001002003")
	if err != nil {
		t.Fatal(err)
	}
	p := &testPickup{task: task, code: code, entry: engine.PickupEntry{PageURL: "https://front.example/mount/p"}}
	if reusable {
		p.entry.RepeatAccess = engine.RepeatByDeployment
	}
	task.Sender = p
	a.execute(createRequest())
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == Preparing })
	return a, p
}

func pickupRequest(id, action, mode string, generation uint64) Request {
	return Request{ID: id, Command: "pickup", OperationID: "operation", TaskID: "engine:1",
		Pickup: &pickup.Input{Action: action, Mode: mode, Generation: generation}}
}

func TestPickupReplayAndCancellationDuringRegistration(t *testing.T) {
	a, p := pickupFixture(t, true)
	open := pickupRequest("1", pickup.Open, pickup.Single, 0)
	if a.execute(open).Error == nil {
		t.Fatal("unpublished share accepted")
	}
	p.task.ready()
	first := a.execute(open)
	if first.Error != nil || first.Snapshot.Shares[0].Pickup.Phase != engine.PairingRegistering {
		t.Fatal("registration not immediately observable")
	}
	if replay := a.execute(open); replay.Error != nil || replay.Snapshot.Revision != first.Snapshot.Revision {
		t.Fatal("replayed opening changed state")
	}
	if a.execute(pickupRequest("2", pickup.Open, pickup.Single, 0)).Error == nil ||
		a.execute(pickupRequest("1", pickup.Open, pickup.Reusable, 0)).Error == nil {
		t.Fatal("accepted obsolete panel or conflicting request")
	}
	closeFirst := pickupRequest("3", pickup.Close, "", 1)
	a.execute(closeFirst)
	if a.execute(open).Error != nil || p.PairingStatus().Phase != engine.PairingClosed {
		t.Fatal("replay revived closed code")
	}
	second := pickupRequest("4", pickup.Open, pickup.Reusable, 1)
	a.execute(second)
	a.execute(second)
	a.execute(open)
	a.execute(closeFirst)
	if s := p.PairingStatus(); s.Generation != 2 || s.Mode != engine.ReusablePickup || s.Phase != engine.PairingRegistering {
		t.Fatal("stale command affected replacement", s)
	}
	stop := a.execute(Request{Command: "stop", TaskID: open.TaskID})
	if stop.Error != nil || stop.Snapshot.Shares[0].Pickup != nil || a.execute(second).Error == nil {
		t.Fatal("stopping share retained pickup")
	}
}

func TestPickupDigitsArePrivateAndScoped(t *testing.T) {
	a, p := pickupFixture(t, false)
	p.task.ready()
	var logs bytes.Buffer
	a.mu.Lock()
	a.deps.log = func(_ string, fields any) { _ = json.NewEncoder(&logs).Encode(fields) }
	a.mu.Unlock()
	open := pickupRequest("1", pickup.Open, pickup.Single, 0)
	first := a.execute(open)
	read := pickupRequest("2", pickup.Read, "", 1)
	if a.execute(read).Error == nil {
		t.Fatal("pending code exposed")
	}
	p.task.mu.Lock()
	p.status.Phase = engine.PairingActive
	p.status.ExpiresAt = time.Now().Add(time.Minute)
	p.task.signal()
	p.task.mu.Unlock()
	active := awaitShare(t, a, open.OperationID, func(s Share) bool { return s.Pickup != nil && s.Pickup.Phase == engine.PairingActive })
	if active.Pickup.PageURL != p.entry.PageURL || active.Pickup.ExpiresAtMS == 0 || active.URL != first.Snapshot.Shares[0].URL {
		t.Fatal("incorrect share or entry")
	}
	if denied := a.execute(pickupRequest("3", pickup.Open, pickup.Reusable, 1)); denied.Error == nil || denied.Error.Code != "pickup_unsupported" {
		t.Fatal("unsupported switch was not refused locally")
	}
	snapshot := a.snapshot()
	private := a.execute(read)
	data, err := private.bytes()
	if err != nil || private.Snapshot != nil || !bytes.Contains(data, []byte(`"pickup_code":"001002003"`)) || snapshot.Revision != a.snapshot().Revision {
		t.Fatal("code was not returned privately")
	}
	a.execute(pickupRequest("4", pickup.Open, pickup.Single, 1))
	if stale := a.execute(read); stale.Error == nil || stale.PickupCode != nil {
		t.Fatal("stale read returned replacement")
	}
	p.task.mu.Lock()
	p.status.Phase = engine.PairingFailed
	p.task.signal()
	p.task.mu.Unlock()
	last := a.snapshot().Shares[0]
	if last.State != Sharing || last.Error != nil || last.URL != active.URL || last.Pickup.Phase != engine.PairingFailed {
		t.Fatal("pickup failure changed share outcome")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	normal, _ := json.Marshal(snapshot)
	for _, value := range []string{logs.String(), string(normal), fmt.Sprintf("%#v", *private.PickupCode)} {
		if bytes.Contains([]byte(value), []byte(p.code.Digits())) {
			t.Fatal("credential leaked")
		}
	}
}
