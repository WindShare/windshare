package peerset

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/peerslot"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type testTimer struct {
	ch       chan time.Time
	duration time.Duration
	mu       sync.Mutex
	stopped  bool
}

func (t *testTimer) C() <-chan time.Time { return t.ch }
func (t *testTimer) Stop()               { t.mu.Lock(); t.stopped = true; t.mu.Unlock() }
func (t *testTimer) fire(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.stopped {
		t.ch <- now
		t.stopped = true
	}
}

type testClock struct {
	mu     sync.Mutex
	now    time.Time
	timers chan *testTimer
}

func newClock() *testClock {
	return &testClock{now: time.Unix(100, 0), timers: make(chan *testTimer, 100)}
}
func (c *testClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *testClock) NewTimer(d time.Duration) Timer {
	timer := &testTimer{ch: make(chan time.Time, 1), duration: d}
	c.timers <- timer
	return timer
}
func (c *testClock) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(time.Second):
		t.Fatal("event did not arrive")
		var zero T
		return zero
	}
}
func nextTimer(t *testing.T, c *testClock, d time.Duration) *testTimer {
	t.Helper()
	timer := receive(t, c.timers)
	if timer.duration != d {
		t.Fatalf("timer %s, want %s", timer.duration, d)
	}
	return timer
}

type fakeAttempt struct {
	ready, done chan struct{}
	once        sync.Once
}

func newAttempt() *fakeAttempt {
	return &fakeAttempt{ready: make(chan struct{}), done: make(chan struct{})}
}
func (a *fakeAttempt) Ready() <-chan struct{} { return a.ready }
func (a *fakeAttempt) Done() <-chan struct{}  { return a.done }
func (a *fakeAttempt) Lane() (session.LaneIdentity, bool) {
	if !signalled(a.ready) {
		return session.LaneIdentity{}, false
	}
	return session.LaneIdentity{ID: 2, Epoch: 1}, true
}
func (a *fakeAttempt) Outcome() v2peer.ReceiverAttemptOutcome { return v2peer.ReceiverAttemptOutcome{} }
func (a *fakeAttempt) Err() error                             { return nil }
func (a *fakeAttempt) Close() error                           { a.once.Do(func() { close(a.done) }); return nil }

type testLaneOwner struct {
	mu   sync.Mutex
	done map[session.LaneIdentity]chan struct{}
}

func newTestLaneOwner() *testLaneOwner {
	return &testLaneOwner{done: make(map[session.LaneIdentity]chan struct{})}
}

func (*testLaneOwner) LaneSet() *transferlanes.Set { return nil }

func (o *testLaneOwner) UsableLaneDone(lane session.LaneIdentity) (<-chan struct{}, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ch, ok := o.done[lane]
	if !ok {
		ch = make(chan struct{})
		o.done[lane] = ch
	}
	return ch, true
}

func (o *testLaneOwner) DetachLane(lane session.LaneIdentity) bool {
	o.mu.Lock()
	ch, ok := o.done[lane]
	if ok {
		delete(o.done, lane)
		close(ch)
	}
	o.mu.Unlock()
	return ok
}

func TestBudgetReplenishesAcrossGenerationsWithoutReset(t *testing.T) {
	now := time.Unix(10, 0)
	budget := NewBudget(now)
	for range 4 {
		refund, delay := budget.reserve(now, DefaultAttemptBudget)
		if refund == nil || delay != 0 {
			t.Fatal("available budget denied")
		}
		refund(DefaultAttemptBudget)
	}
	if refund, delay := budget.reserve(now, DefaultAttemptBudget); refund != nil || delay <= 0 {
		t.Fatal("active-time debt not enforced")
	}
	// A new protocol/network owner shares the same receive budget.
	fresh, _ := newTestPeerSet(t, Config{Budget: budget})
	if fresh.config.Budget != budget {
		t.Fatal("generation replaced the receive budget")
	}
	refund, delay := budget.reserve(now.Add(RefillWindow), DefaultAttemptBudget)
	if refund == nil || delay != 0 {
		t.Fatal("budget did not replenish")
	}
	refund(0)
	refund(0)
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.active != float64(ActiveTimePerWindow) {
		t.Fatal("unused reservation not refunded once")
	}
}

func TestAttemptCountRemainsBoundedWhenSetupFailsImmediately(t *testing.T) {
	now := time.Unix(10, 0)
	budget := NewBudget(now)
	for range AttemptsPerWindow {
		refund, _ := budget.reserve(now, DefaultAttemptBudget)
		if refund == nil {
			t.Fatal("early depletion")
		}
		refund(0)
	}
	if refund, delay := budget.reserve(now, DefaultAttemptBudget); refund != nil || delay != RefillWindow/AttemptsPerWindow {
		t.Fatal("count bucket bypassed")
	}
	if refund, _ := budget.reserve(now.Add(-time.Hour), DefaultAttemptBudget); refund != nil {
		t.Fatal("clock reversal replenished budget")
	}
}

func TestPrewarmContentTakeoverRetainsSameAttemptAndReleasesOnDemandEnd(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	attempts := make(chan *fakeAttempt, 2)
	path, err := owner.Open(context.Background(), PathConfig{Demand: BrowseDemand, Content: newTestLaneOwner(), Start: func(context.Context, v2signal.Binding) (Attempt, error) {
		attempt := newAttempt()
		attempts <- attempt
		return attempt, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	attempt := receive(t, attempts)
	nextTimer(t, clock, DefaultAttemptBudget)
	close(attempt.ready)
	receive(t, path.Ready())
	hold := nextTimer(t, clock, PrewarmRetention)
	if err := path.SetDemand(ContentDemand); err != nil {
		t.Fatal(err)
	}
	// Even a raced retention expiration cannot end newly active content demand.
	hold.fire(clock.Now())
	select {
	case <-path.Done():
		t.Fatal("takeover lost lane")
	default:
	}
	if _, ok := path.Lane(); !ok {
		t.Fatal("admitted lane unavailable")
	}
	if err := path.SetDemand(NoDemand); err != nil {
		t.Fatal(err)
	}
	receive(t, path.Done())
	if !path.Result().Stopped {
		t.Fatal("demand end not locally owned")
	}
	if err := path.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-attempt.done:
	default:
		t.Fatal("attempt owner not released")
	}
}

func TestPrewarmHasOneAttemptAndBoundedRetention(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	attempt := newAttempt()
	path, err := owner.Open(context.Background(), PathConfig{Demand: BrowseDemand, Content: newTestLaneOwner(), Start: func(context.Context, v2signal.Binding) (Attempt, error) { return attempt, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer path.Close()
	nextTimer(t, clock, DefaultAttemptBudget)
	close(attempt.ready)
	receive(t, path.Ready())
	nextTimer(t, clock, PrewarmRetention).fire(clock.Now())
	receive(t, attempt.Done())
	if _, err = owner.Open(context.Background(), PathConfig{Demand: BrowseDemand, Content: newTestLaneOwner(), Start: func(context.Context, v2signal.Binding) (Attempt, error) {
		t.Fatal("second prewarm started")
		return nil, nil
	}}); err == nil {
		t.Fatal("session prewarmed twice")
	}
}

func TestRetryAdvancesIdentityAndWaveCannotTruncateICEOpportunity(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	bindings := make(chan v2signal.Binding, 4)
	attempts := make(chan *fakeAttempt, 4)
	path, err := owner.Open(context.Background(), PathConfig{Demand: ContentDemand, StopAfterWave: true, Content: newTestLaneOwner(), Start: func(_ context.Context, binding v2signal.Binding) (Attempt, error) {
		bindings <- binding
		a := newAttempt()
		attempts <- a
		return a, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	first := receive(t, bindings)
	a := receive(t, attempts)
	nextTimer(t, clock, DefaultAttemptBudget)
	a.Close()
	backoff := nextTimer(t, clock, time.Second)
	clock.advance(time.Second)
	backoff.fire(clock.Now())
	second := receive(t, bindings)
	receive(t, attempts)
	if first.PeerPathID != second.PeerPathID || first.AttemptID == second.AttemptID || second.AttemptSequence != 2 {
		t.Fatal("fresh retry lost stable identity")
	}
	timer := nextTimer(t, clock, DefaultAttemptBudget)
	clock.advance(DefaultAttemptBudget)
	timer.fire(clock.Now())
	backoff = nextTimer(t, clock, 2*time.Second)
	clock.advance(2 * time.Second)
	backoff.fire(clock.Now())
	receive(t, path.Done())
	if !errors.Is(path.Err(), ErrWaveExhausted) {
		t.Fatal("wave admitted shortened attempt")
	}
}

func TestPathIdentityAndCapacityAreIndependent(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	var session protocolsession.ProtocolSessionID
	started := make(chan struct{}, MaximumPaths)
	start := func(context.Context, v2signal.Binding) (Attempt, error) {
		started <- struct{}{}
		return newAttempt(), nil
	}
	paths := make([]*Path, 0, MaximumPaths)
	for i := range MaximumPaths {
		session[0] = byte(i/peerslot.Count + 1)
		path, err := owner.Open(context.Background(), PathConfig{SessionID: session, PeerPathID: v2signal.PeerPathID{byte(i + 1)}, Demand: ContentDemand, Content: newTestLaneOwner(), Start: start})
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	// Each path gets an independent lifecycle, while the receive account
	// reserves enough elapsed-time budget before admitting concurrent attempts.
	for range int(ActiveTimePerWindow / DefaultAttemptBudget) {
		receive(t, started)
	}
	if _, err := owner.Open(context.Background(), PathConfig{Content: newTestLaneOwner(), Start: start}); err == nil {
		t.Fatal("unbounded paths")
	}
	for _, path := range paths {
		path.SetDemand(NoDemand)
		receive(t, path.Done())
	}
}
