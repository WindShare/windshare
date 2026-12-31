package relayset

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestCanaryStartsAfterEveryActiveFailsAndKeepsPendingRoutes(t *testing.T) {
	var slogOutput bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&slogOutput, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	primary := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	reject := make(chan struct{})
	plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: "retrying"}, {URL: "rejected"}}, Standby: []relayplan.Candidate{{URL: "standby", Canary: true}}}
	standby := make(chan struct{})
	var owner atomic.Pointer[Sender]
	fallbacks := make(chan Fallback, 2)
	set, err := NewPlannedSender(t.Context(), plan, func(ctx context.Context, url string) (SenderEndpoint, error) {
		switch url {
		case "retrying":
			return primary, nil
		case "rejected":
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-reject:
				return nil, errors.New("registration denied")
			}
		default:
			close(standby)
			return newEndpoint(), nil
		}
	}, &SenderStartup{ObserveFallback: func(event Fallback) {
		// Reentering Sender proves s.mu was released before notifying observers.
		if current := owner.Load(); current != nil {
			_ = current.Status()
			_ = current.Registrations()
		}
		fallbacks <- event
	}})
	if err != nil {
		t.Fatal(err)
	}
	owner.Store(set)
	defer cleanupSet(t, set)
	waitValue(t, primary.observed)
	primary.publish(RegistrationRetrying)
	if got := set.Registrations().Candidates; !slices.Equal(got, []string{"rejected", "retrying"}) {
		t.Fatalf("premature fallback: %v", got)
	}
	close(reject)
	waitValue(t, standby)
	event := waitValue(t, fallbacks)
	if event.Reason != FallbackReasonWaveFallback || event.Tier != relayplan.TierOfficialCanary ||
		!slices.Equal(event.Active, []string{"retrying", "rejected"}) || !slices.Equal(event.Next, []string{"standby"}) {
		t.Fatalf("unexpected fallback event: %+v", event)
	}
	if err := set.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := set.Registrations()
	if set.ReadyRelayURL() != "standby" || !slices.Equal(got.Candidates, []string{"retrying", "standby"}) || !slices.Equal(got.Rejected, []string{"rejected"}) {
		t.Fatal(set.ReadyRelayURL(), got)
	}
	if slogOutput.Len() != 0 {
		t.Fatalf("fallback bypassed observer via slog: %s", slogOutput.String())
	}
}

func TestCanaryCannotStartAfterPublication(t *testing.T) {
	active := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: "active"}}, Standby: []relayplan.Candidate{{URL: "dormant", Canary: true}}}
	set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
		if url != "active" {
			t.Errorf("dialed dormant relay %s", url)
		}
		return active, nil
	}, &SenderStartup{ObserveFallback: func(event Fallback) {
		t.Errorf("unexpected fallback after publication: %+v", event)
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSet(t, set)
	waitValue(t, active.observed)
	active.publish(RegistrationAvailable)
	close(active.ready)
	if err := set.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	active.publish(RegistrationRetrying)
	set.Wake()
	if got := set.Registrations().Candidates; !slices.Equal(got, []string{"active"}) {
		t.Fatal(got)
	}
}

func TestCanaryReusesLastLinkSlotWithoutExceedingLimit(t *testing.T) {
	plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: "active"}}, Standby: []relayplan.Candidate{{URL: "canary", Canary: true}}}
	for i := range MaximumEndpoints - 1 {
		plan.Configured = append(plan.Configured, relayplan.Candidate{URL: fmt.Sprint(i)})
	}
	set, err := NewPlannedSender(t.Context(), plan, func(ctx context.Context, url string) (SenderEndpoint, error) {
		switch url {
		case "active":
			return nil, errors.New("refused")
		case "canary":
			return newEndpoint(), nil
		default:
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSet(t, set)
	if err := set.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := set.Registrations().Candidates
	if len(got) != MaximumEndpoints || slices.Contains(got, "active") || !slices.Contains(got, "canary") {
		t.Fatal(got)
	}
}

type racedRegistrationEndpoint struct {
	*SenderLifecycle
	onAvailable func()
	waitDone    chan struct{}
}

func (e *racedRegistrationEndpoint) ObserveRegistration(observer func(RegistrationUpdate)) {
	e.SenderLifecycle.ObserveRegistration(func(update RegistrationUpdate) {
		if update.State == RegistrationAvailable && e.onAvailable != nil {
			e.onAvailable()
		}
		observer(update)
	})
}

func (e *racedRegistrationEndpoint) WaitReady(ctx context.Context) error {
	defer close(e.waitDone)
	return e.SenderLifecycle.WaitReady(ctx)
}

func TestPublicationClosesConnectionRacingRegistrationCallback(t *testing.T) {
	const winner, excluded = "https://winner.example", "https://excluded.example"
	plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: winner}, {URL: excluded}}}
	admissions := NewNetworkAdmissions(plan, nil, nil)
	conn := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, errors.New("retired connection served accept")
		},
	}
	release := make(chan struct{})
	cfg := newSenderRelayTestConfig(t, nil, &senderRelayTestDialer{
		dial: func(ctx context.Context, _ relayv2.SenderConfig) (SenderConnection, error) {
			select {
			case <-release:
				return NewSenderConnection(conn), nil
			case <-ctx.Done():
				return SenderConnection{}, ctx.Err()
			}
		},
	}, nil)
	cfg.Candidate.PublicURL = excluded
	cfg.Attempts = admissions.Control(excluded)
	lifecycle, err := NewSenderLifecycle(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Publication can legitimately exclude an endpoint even after its
	// handshake wins a permit, before the sender observes admission.
	var set *Sender
	raced := &racedRegistrationEndpoint{
		SenderLifecycle: lifecycle, waitDone: make(chan struct{}),
		onAvailable: func() {
			set.FreezeRegistrations(func(url string) bool { return url == winner })
		},
	}
	set, err = NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
		if url == winner {
			return newEndpoint(), nil
		}
		return raced, nil
	}, &SenderStartup{Admissions: admissions})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { set.StopRecovery(); set.workers.Wait() }()
	if err := set.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitValue(t, raced.waitDone)
	if conn.closeCalls.Load() != 1 || conn.acceptCalls.Load() != 0 {
		t.Fatalf("retired connection: closes=%d accepts=%d", conn.closeCalls.Load(), conn.acceptCalls.Load())
	}
	lifecycle.mu.Lock()
	installed, generation, reg := lifecycle.connection.valid(), lifecycle.generation, lifecycle.registration.State
	lifecycle.mu.Unlock()
	if installed || generation != 0 || reg != RegistrationPending {
		t.Fatalf("retired lifecycle retained state: installed=%v generation=%d registration=%v", installed, generation, reg)
	}
	admissions.mu.Lock()
	active, primary := admissions.active, admissions.primary
	admissions.mu.Unlock()
	if active != 0 || primary != -1 {
		t.Fatalf("retired lifecycle retained admission slot: active=%d primary=%d", active, primary)
	}
	if got := set.Registrations().Candidates; !slices.Equal(got, []string{winner}) {
		t.Fatal(got)
	}
}

func TestSubstituteUsesActiveAlternateAndNeverPromotesCanaryOrDeferred(t *testing.T) {
	cn1 := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	cn2 := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	global1 := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	plan := relayplan.Plan{
		Network: []relayplan.Candidate{
			{URL: "cn1", Source: relayplan.Official, Zone: "cn"},
			{URL: "global1", Source: relayplan.Official, Zone: "global"},
		},
		Standby: []relayplan.Candidate{
			{URL: "cn2", Source: relayplan.Official, Zone: "cn"},
			{URL: "cn-deferred", Source: relayplan.Official, Zone: "cn", ServerRetryAt: time.Now().Add(time.Minute)},
			{URL: "cn-canary", Source: relayplan.Official, Zone: "cn", Canary: true},
		},
	}
	standbyDialed := make(chan string, 2)
	fallbacks := make(chan Fallback, 4)
	set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
		switch url {
		case "cn1":
			return cn1, nil
		case "cn2":
			return cn2, nil
		case "global1":
			return global1, nil
		case "cn-deferred":
			standbyDialed <- url
			return &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}, nil
		case "cn-canary":
			standbyDialed <- url
			return newEndpoint(), nil
		default:
			return nil, fmt.Errorf("unexpected relay %s", url)
		}
	}, &SenderStartup{ObserveFallback: func(event Fallback) { fallbacks <- event }})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSet(t, set)
	waitValue(t, cn1.observed)
	waitValue(t, global1.observed)

	cn1.publish(RegistrationRetrying)
	waitValue(t, cn2.observed)
	event := waitValue(t, fallbacks)
	if event.Reason != FallbackReasonZoneSubstitute || event.Tier != relayplan.TierOfficialActive ||
		!slices.Equal(event.Active, []string{"cn1"}) || !slices.Equal(event.Next, []string{"cn2"}) {
		t.Fatalf("unexpected active substitution event: %+v", event)
	}
	if got := set.Registrations().Candidates; !slices.Equal(got, []string{"cn2", "global1"}) {
		t.Fatalf("unexpected candidates after active substitution: %v", got)
	}

	// Failing the last active cn route must skip both server-backoff deferred
	// routes and canaries while active global1 is still pending.
	cn2.publish(RegistrationRetrying)
	if got := set.Registrations().Candidates; !slices.Equal(got, []string{"cn2", "global1"}) {
		t.Fatalf("standby promoted prematurely: %v", got)
	}
	select {
	case url := <-standbyDialed:
		t.Fatalf("standby %s dialed while active global1 was still pending", url)
	default:
	}

	// Once every active route has failed, standby waves start in order while
	// keeping retrying active routes alive.
	global1.publish(RegistrationRetrying)
	if got := waitValue(t, standbyDialed); got != "cn-deferred" {
		t.Fatalf("expected deferred wave before canary, got %s", got)
	}
	event = waitValue(t, fallbacks)
	if event.Reason != FallbackReasonWaveFallback || event.Tier != relayplan.TierOfficialDeferred ||
		!slices.Equal(event.Active, []string{"cn2", "global1"}) || !slices.Equal(event.Next, []string{"cn-deferred"}) {
		t.Fatalf("unexpected wave fallback event: %+v", event)
	}
}

func TestAuthorizationWaitPreservesActiveOfficialRoutesWithoutChurn(t *testing.T) {
	cn1 := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	global1 := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	plan := relayplan.Plan{
		Network: []relayplan.Candidate{
			{URL: "cn1", Source: relayplan.Official, Zone: "cn"},
			{URL: "global1", Source: relayplan.Official, Zone: "global"},
		},
		Standby: []relayplan.Candidate{
			{URL: "cn2", Source: relayplan.Official, Zone: "cn"},
			{URL: "global2", Source: relayplan.Official, Zone: "global"},
			{URL: "cn-canary", Source: relayplan.Official, Zone: "cn", Canary: true},
			{URL: "global-canary", Source: relayplan.Official, Zone: "global", Canary: true},
		},
	}
	set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
		switch url {
		case "cn1":
			return cn1, nil
		case "global1":
			return global1, nil
		default:
			t.Errorf("unexpected standby dial during authorization wait: %s", url)
			return nil, fmt.Errorf("unexpected standby %s", url)
		}
	}, &SenderStartup{ObserveFallback: func(event Fallback) {
		t.Errorf("unexpected fallback during authorization wait: %+v", event)
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSet(t, set)
	waitValue(t, cn1.observed)
	waitValue(t, global1.observed)

	cn1.publish(RegistrationNeedsUserAuthorization)
	if set.Status().Authorization != NoAuthorizationAction {
		t.Fatal("authorization required while global1 is still pending")
	}
	global1.publish(RegistrationNeedsUserAuthorization)
	if status := set.Status(); status.Authorization != AuthorizationRequired {
		t.Fatalf("expected authorization required, got %+v", status)
	}
	if got := set.Registrations().Candidates; !slices.Equal(got, []string{"cn1", "global1"}) {
		t.Fatalf("official active pair churned during authorization wait: %v", got)
	}

	global1.publish(RegistrationAvailable)
	close(global1.ready)
	if err := set.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if set.ReadyRelayURL() != "global1" || !slices.Equal(set.Registrations().Candidates, []string{"cn1", "global1"}) {
		t.Fatalf("unexpected ready state: ready=%s regs=%+v", set.ReadyRelayURL(), set.Registrations())
	}
}

func TestCooledCommunityStandbySplitsDialableFromServerRetryWave(t *testing.T) {
	now := time.Now()
	softNamed := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	softIP := &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
	plan := relayplan.Plan{
		Decision: relayplan.Decision{CooldownFallback: true},
		Network: []relayplan.Candidate{
			{URL: "soft-named", Source: relayplan.Community, CooldownUntil: now.Add(15 * time.Second)},
		},
		Standby: []relayplan.Candidate{
			{URL: "soft-ip", Source: relayplan.Community, IPLiteral: true, CooldownUntil: now.Add(20 * time.Second)},
			{URL: "deferred-ip", Source: relayplan.Community, IPLiteral: true, ServerRetryAt: now.Add(time.Minute)},
		},
	}
	deferredDialed := make(chan struct{})
	fallbacks := make(chan Fallback, 4)
	set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
		switch url {
		case "soft-named":
			return softNamed, nil
		case "soft-ip":
			return softIP, nil
		case "deferred-ip":
			close(deferredDialed)
			return newEndpoint(), nil
		default:
			return nil, fmt.Errorf("unexpected relay %s", url)
		}
	}, &SenderStartup{ObserveFallback: func(event Fallback) { fallbacks <- event }})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSet(t, set)
	waitValue(t, softNamed.observed)

	softNamed.publish(RegistrationRetrying)
	waitValue(t, softIP.observed)
	event := waitValue(t, fallbacks)
	if event.Reason != FallbackReasonWaveFallback || event.Tier != relayplan.TierCommunityIPLiteral ||
		!slices.Equal(event.Next, []string{"soft-ip"}) {
		t.Fatalf("soft IP wave merged with ServerRetryAt peer: %+v", event)
	}
	select {
	case <-deferredDialed:
		t.Fatal("server-deferred IP peer dialed alongside dialable soft-cooled IP wave")
	default:
	}

	softIP.publish(RegistrationRetrying)
	waitValue(t, deferredDialed)
	event = waitValue(t, fallbacks)
	if event.Reason != FallbackReasonWaveFallback || event.Tier != relayplan.TierCommunityIPLiteralDeferred ||
		!slices.Equal(event.Next, []string{"deferred-ip"}) {
		t.Fatalf("unexpected deferred fallback event: %+v", event)
	}
	if err := set.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if set.ReadyRelayURL() != "deferred-ip" {
		t.Fatalf("ready relay = %q, want deferred-ip", set.ReadyRelayURL())
	}
}
