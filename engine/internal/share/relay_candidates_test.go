package share

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayprofile"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestNativeSourceReservationFollowsEachAttempt(t *testing.T) {
	if nativeReserveSource(nil) != nil {
		t.Fatal("a route without source limits acquired a reservation callback")
	}
	changed := make(chan struct{})
	next := relayprofile.SourceReservation{Changed: changed}
	reserve := nativeReserveSource(func() relayprofile.SourceReservation { return next })
	if wait := reserve(); wait.Changed != changed || wait.Release != nil {
		t.Fatal("waiting for capacity lost the original wake signal")
	}
	close(changed)
	checkDone := make(chan struct{})
	next = relayprofile.SourceReservation{CheckDone: checkDone}
	if check := reserve(); check.CheckDone != checkDone || check.Changed != nil {
		t.Fatal("a pending source check became an unbounded quota wait")
	}
	close(checkDone)
	failure := errors.New("verification failed")
	next = relayprofile.SourceReservation{Failure: failure, RetryAfter: time.Minute}
	if retry := reserve(); retry.Failure != failure || retry.RetryAfter != time.Minute {
		t.Fatal("recovery lost the verification failure or its backoff")
	}
	released := false
	next = relayprofile.SourceReservation{Release: func() { released = true }}
	slot := reserve()
	if slot.Release == nil || released {
		t.Fatal("the sender did not receive ownership of the source slot")
	}
	slot.Release()
	if !released {
		t.Fatal("retiring the connection did not release its source slot")
	}
}

func TestEveryRelayReceivesOnlyItsOwnRegistrationCredential(t *testing.T) {
	candidates := []relayprofile.Registration{
		{PublicURL: "https://one.example", Authorization: relayset.StaticKey("private-one")},
		{PublicURL: "https://two.example", Authorization: relayset.StaticKey("private-two")},
	}
	dependencies := nativeDependencies(t)
	assembled := make(chan relayprofile.Registration, len(candidates))
	dependencies.Relay = func(config relayset.SenderLifecycleConfig) (Relay, error) {
		assembled <- relayprofile.Registration{PublicURL: config.Candidate.PublicURL, Authorization: config.Candidate.Authorization}
		return &readyEndpoint{testRelays: &testRelays{step: func(string) {}, stopped: make(chan struct{})}}, nil
	}
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(task.ErrShareStopped)
	root := t.TempDir()
	done := make(chan task.Completion[Result], 1)
	go func() {
		done <- Run(ctx, Request{Source: nativeSource([]string{root}), Relays: candidates}, dependencies)
	}()
	ready, err := dependencies.Controller.Ready(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ready.Capability.Relays, []string{candidates[0].PublicURL, candidates[1].PublicURL}) {
		t.Fatal("capability did not retain exactly the public candidate set")
	}
	for range candidates {
		select {
		case candidate := <-assembled:
			if !slices.Contains(candidates, candidate) {
				t.Fatal("registration authority moved across candidate boundaries")
			}
		case <-time.After(testWaitTimeout):
			t.Fatal("candidate was not assembled")
		}
	}
	stop(task.ErrShareStopped)
	if result := awaitResult(t, done); result.Err != nil {
		t.Fatal(result.Err)
	}
}

func TestCanaryRegistersTheSamePreparedShareUsingItsOwnCredential(t *testing.T) {
	active := relayprofile.Registration{PublicURL: "https://active.example", Authorization: relayset.StaticKey("active-token")}
	canary := relayprofile.Registration{PublicURL: "https://canary.example", Authorization: relayset.StaticKey("canary-token")}
	dependencies := nativeDependencies(t)
	dependencies.Relays = PlannedRelays(relayplan.Plan{Network: []relayplan.Candidate{{URL: active.PublicURL}},
		Standby: []relayplan.Candidate{{URL: canary.PublicURL, Canary: true}}}, nil)
	attempts := make(chan relayset.SenderLifecycleConfig, 2)
	dependencies.Relay = func(config relayset.SenderLifecycleConfig) (Relay, error) {
		attempts <- config
		if config.Candidate.PublicURL == active.PublicURL {
			return nil, errors.New("relay refused registration")
		}
		return &readyEndpoint{testRelays: &testRelays{step: func(string) {}, stopped: make(chan struct{})}}, nil
	}
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(task.ErrShareStopped)
	request := Request{Source: nativeSource([]string{t.TempDir()}), Relays: []relayprofile.Registration{active}, Standby: []relayprofile.Registration{canary}}
	done := make(chan task.Completion[Result], 1)
	go func() { done <- Run(ctx, request, dependencies) }()
	wait, cancel := context.WithTimeout(ctx, testWaitTimeout)
	defer cancel()
	ready, err := dependencies.Controller.Ready(wait)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ready.Registrations.Candidates, []string{canary.PublicURL}) {
		t.Fatal(ready.Registrations)
	}
	first, second := <-attempts, <-attempts
	if first.Candidate.Authorization != active.Authorization || second.Candidate.Authorization != canary.Authorization ||
		first.Fresh.ShareID != second.Fresh.ShareID || first.Fresh.ShareInstance != second.Fresh.ShareInstance ||
		first.Fresh.DescriptorDigest != second.Fresh.DescriptorDigest || first.ResumeToken == second.ResumeToken {
		t.Fatal("fallback changed the share identity or reused endpoint-specific authority")
	}
	stop(task.ErrShareStopped)
	if result := awaitResult(t, done); result.Err != nil {
		t.Fatal(result.Err)
	}
}

type deferredRelayEndpoint struct {
	*readyEndpoint
	ready    chan struct{}
	observed chan struct{}
	mu       sync.Mutex
	observer func(relayset.RegistrationUpdate)
}

func (e *deferredRelayEndpoint) WaitReady(ctx context.Context) error {
	select {
	case <-e.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *deferredRelayEndpoint) ObserveRegistration(observe func(relayset.RegistrationUpdate)) {
	e.mu.Lock()
	e.observer = observe
	e.mu.Unlock()
	observe(relayset.RegistrationUpdate{State: relayset.RegistrationPending})
	close(e.observed)
}

func (e *deferredRelayEndpoint) admit() {
	e.mu.Lock()
	observer := e.observer
	e.mu.Unlock()
	if observer != nil {
		observer(relayset.RegistrationUpdate{State: relayset.RegistrationAvailable})
	}
	close(e.ready)
}

func (*deferredRelayEndpoint) CompleteObservations() relayv2.LifecycleObservationCompletion {
	return relayv2.LifecycleObservationCompletion{}
}

func TestColdDiscoveryUsesActualPublishedRouteForIdlePolicy(t *testing.T) {
	const own, peer, standby = "https://own.example", "https://peer.example", "https://standby.example"
	for _, winner := range []string{own, peer, standby} {
		t.Run(winner, func(t *testing.T) {
			started := make(chan struct{})
			route := &relayprofile.CommunityRoute{Client: &http.Client{}, Origin: "https://front.example", Check: func(context.Context) (relayprofile.ReserveSource, error) { return nil, nil }}
			route.Ready.Store(true)
			discovery := &community.Startup{Lookup: func(ctx context.Context) (relayplan.Candidate, relayprofile.Registration) {
				close(started)
				if winner == own {
					<-ctx.Done()
				}
				return relayplan.Candidate{URL: peer, Identity: peer, Source: relayplan.Community, Verified: true}, relayprofile.Registration{PublicURL: peer, Community: route}
			}}
			discovery.Standbys = func(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
				if winner != standby || discovery.Resolved(peer) == nil {
					t.Error("consulted standbys without a failed first registration")
				}
				return slices.Values([][]relayplan.Candidate{discovery.Bind(ctx, []community.Relay{{
					Candidate:    relayplan.Candidate{URL: standby, Identity: standby, Source: relayplan.Community, Verified: true},
					Registration: relayprofile.Registration{PublicURL: standby, Community: route},
				}})})
			}
			d := nativeDependencies(t)
			d.PollNetwork = func(ctx context.Context, _ func()) { <-ctx.Done() }
			plan := relayplan.Plan{Configured: []relayplan.Candidate{{URL: own, Source: relayplan.Configured}}}
			d.Relays = PlannedRelays(plan, &relayset.SenderStartup{
				DiscoverCommunity: discovery.Resolve, CommunityStandbys: discovery.Standbys,
			})
			d.Relay = func(cfg relayset.SenderLifecycleConfig) (Relay, error) {
				<-started
				if cfg.Candidate.PublicURL != winner {
					return nil, errors.New("unavailable")
				}
				if winner != own && (cfg.HTTPClient != route.Client || cfg.Origin != route.Origin || cfg.Candidate.Authorization != nil) {
					t.Error("community registration lost its dial policy")
				}
				return &readyEndpoint{testRelays: &testRelays{step: func(string) {}, stopped: make(chan struct{})}}, nil
			}
			ctx, stop := context.WithCancelCause(t.Context())
			defer stop(task.ErrShareStopped)
			request := Request{Source: nativeSource([]string{t.TempDir()}), IdlePolicy: DesktopIdlePolicy(),
				Relays: []relayprofile.Registration{{PublicURL: own}}, Discovery: discovery}
			done := make(chan task.Completion[Result], 1)
			go func() { done <- Run(ctx, request, d) }()
			wait, cancel := context.WithTimeout(ctx, testWaitTimeout)
			defer cancel()
			ready, err := d.Controller.Ready(wait)
			if err != nil {
				t.Fatal(err)
			}
			want := desktopConfiguredTimeout
			if winner != own {
				want = publicTimeout
			}
			if got := d.Controller.IdleStatus(); got.Timeout != want || !slices.Contains(ready.Registrations.Admitted, winner) {
				t.Fatalf("idle=%+v registrations=%+v", got, ready.Registrations)
			}
			stop(task.ErrShareStopped)
			if result := awaitResult(t, done); result.Err != nil {
				t.Fatal(result.Err)
			}
		})
	}
}

func TestSharePublicationRetiresUnverifiedCommunityRouteBeforeRegistration(t *testing.T) {
	const (
		officialURL = "https://official.example"
		warmURL     = "https://comm-warm.example"
		coldURL     = "https://comm-cold.example"
	)
	coldEntered := make(chan struct{})
	coldCheckDone := make(chan struct{})
	var coldPrepared atomic.Int32
	warmEndpoint := &deferredRelayEndpoint{
		readyEndpoint: &readyEndpoint{testRelays: &testRelays{step: func(string) {}, stopped: make(chan struct{})}},
		ready:         make(chan struct{}),
		observed:      make(chan struct{}),
	}

	coldRoute := &relayprofile.CommunityRoute{
		Client: &http.Client{},
		Origin: "https://front.example",
		Check: func(ctx context.Context) (relayprofile.ReserveSource, error) {
			close(coldEntered)
			<-ctx.Done()
			close(coldCheckDone)
			// Return nil even after ctx cancellation to exercise the post-Check ctx guard.
			return nil, nil
		},
	}
	warmRoute := &relayprofile.CommunityRoute{
		Client: &http.Client{},
		Origin: "https://front.example",
		Check:  func(context.Context) (relayprofile.ReserveSource, error) { return nil, nil },
	}
	warmRoute.Ready.Store(true)

	stream, err := diagnostics.NewStream(64, nil)
	if err != nil {
		t.Fatal(err)
	}
	dependencies := nativeDependencies(t)
	dependencies.PollNetwork = func(ctx context.Context, _ func()) { <-ctx.Done() }
	dependencies.Relays = PlannedRelays(relayplan.Plan{
		Network: []relayplan.Candidate{
			{URL: officialURL, Source: relayplan.Official, Zone: "cn"},
			{URL: warmURL, Source: relayplan.Community, Verified: true},
			{URL: coldURL, Source: relayplan.Community},
		},
	}, nil)
	dependencies.Relay = func(config relayset.SenderLifecycleConfig) (Relay, error) {
		switch config.Candidate.PublicURL {
		case officialURL:
			awaitShareSignal(t, coldEntered)
			return &readyEndpoint{testRelays: &testRelays{step: func(string) {}, stopped: make(chan struct{})}}, nil
		case warmURL:
			return warmEndpoint, nil
		case coldURL:
			coldPrepared.Add(1)
			return &readyEndpoint{testRelays: &testRelays{step: func(string) {}, stopped: make(chan struct{})}}, nil
		default:
			return nil, errors.New("unexpected relay " + config.Candidate.PublicURL)
		}
	}

	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(task.ErrShareStopped)
	request := Request{
		Source: nativeSource([]string{t.TempDir()}),
		Relays: []relayprofile.Registration{
			{PublicURL: officialURL, Authorization: relayset.StaticKey("official-token")},
			{PublicURL: warmURL, Community: warmRoute},
			{PublicURL: coldURL, Community: coldRoute},
		},
		Diagnostics: stream.Sink(),
	}
	done := make(chan task.Completion[Result], 1)
	go func() { done <- Run(ctx, request, dependencies) }()

	wait, cancel := context.WithTimeout(ctx, testWaitTimeout)
	defer cancel()
	ready, err := dependencies.Controller.Ready(wait)
	if err != nil {
		t.Fatal(err)
	}
	awaitShareSignal(t, coldCheckDone)
	awaitShareSignal(t, warmEndpoint.observed)

	if !slices.Equal(ready.Registrations.Candidates, []string{warmURL, officialURL}) {
		t.Fatalf("published candidates = %v, want [%s %s]", ready.Registrations.Candidates, warmURL, officialURL)
	}
	if len(ready.Registrations.Rejected) != 0 {
		t.Fatalf("retired unverified route polluted Rejected: %v", ready.Registrations.Rejected)
	}
	if status, ok := dependencies.Controller.RelayStatus(); !ok || status.Availability.Total != 2 || status.Availability.Available != 1 {
		t.Fatalf("relay status after publication = (%+v, %v), want Total=2 Available=1", status, ok)
	}

	// Verified community route stays alive and finishes registering after publication.
	warmEndpoint.admit()
	deadline := time.Now().Add(testWaitTimeout)
	for {
		status, ok := dependencies.Controller.RelayStatus()
		if ok && status.Availability.Available == 2 && status.Availability.Total == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("verified community route did not admit after publication: (%+v, %v)", status, ok)
		}
		time.Sleep(time.Millisecond)
	}

	stop(task.ErrShareStopped)
	if result := awaitResult(t, done); result.Err != nil {
		t.Fatal(result.Err)
	}
	if coldPrepared.Load() != 0 || coldRoute.Ready.Load() {
		t.Fatalf("retired unverified community route progressed after cancellation: prepared=%d ready=%v",
			coldPrepared.Load(), coldRoute.Ready.Load())
	}

	stream.Close()
	var retiredRelays []string
	for record := range stream.Records() {
		if record.Name() != "share_publication_retired_unverified_routes" {
			continue
		}
		raw, err := record.Payload().Get("retired_relays").MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &retiredRelays); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(retiredRelays, []string{coldURL}) {
		t.Fatalf("retired diagnostic = %v, want [%s]", retiredRelays, coldURL)
	}
}

type eligibilityAuthSource struct {
	eligible *atomic.Bool
}

func (s eligibilityAuthSource) ReserveRegistrationAuthorization() relayset.Authorization {
	return relayset.Authorization{State: relayset.AuthorizationReady, Anonymous: true}
}

func (s eligibilityAuthSource) ReserveRecoveryAuthorization() relayset.Authorization {
	return s.ReserveRegistrationAuthorization()
}

func (eligibilityAuthSource) InvalidateAnonymous() {}

func (s eligibilityAuthSource) EligibleForShare() bool {
	return s.eligible.Load()
}

func TestSharePublicationRetiresAnonymousIneligibleOfficialRouteAndDefersReadyAvailability(t *testing.T) {
	const (
		euURL   = "https://eu1.example"
		cnMount = "https://cn1.example/team%2Fone"
		cnURL   = cnMount + "?ticket=private-route"
	)
	var cnEligible atomic.Bool
	cnEligible.Store(true)
	cnEndpoint := &deferredRelayEndpoint{
		readyEndpoint: &readyEndpoint{testRelays: &testRelays{step: func(string) {}, stopped: make(chan struct{})}},
		ready:         make(chan struct{}),
		observed:      make(chan struct{}),
	}

	stream, err := diagnostics.NewStream(64, nil)
	if err != nil {
		t.Fatal(err)
	}
	var availMu sync.Mutex
	var availEvents []relayset.SenderAvailability
	var prePublishStateNotifications atomic.Int32
	dependencies := nativeDependencies(t)
	dependencies.PollNetwork = func(ctx context.Context, _ func()) { <-ctx.Done() }
	dependencies.Control.StateChanged = func() {
		// StateChanged runs under Sender.mu during ObserveStatus, so only inspect
		// Controller.Startup (never RelayStatus) here.
		if _, _, settled := dependencies.Controller.Startup(); !settled {
			prePublishStateNotifications.Add(1)
		}
	}
	dependencies.Control.Emit = func(event task.Event) bool {
		if obs, ok := event.(Observation); ok && obs.RelayAvailability != nil {
			availMu.Lock()
			availEvents = append(availEvents, *obs.RelayAvailability)
			availMu.Unlock()
		}
		return true
	}
	dependencies.Relays = PlannedRelays(relayplan.Plan{
		Network: []relayplan.Candidate{
			{URL: euURL, Source: relayplan.Official, Zone: "global"},
			{URL: cnURL, Source: relayplan.Official, Zone: "cn"},
		},
	}, nil)
	dependencies.Relay = func(config relayset.SenderLifecycleConfig) (Relay, error) {
		if config.Candidate.PublicURL == euURL {
			// Simulate eu1 committing anonymous attribution before publication freezes candidates.
			cnEligible.Store(false)
			return &readyEndpoint{testRelays: &testRelays{step: func(string) {}, stopped: make(chan struct{})}}, nil
		}
		return cnEndpoint, nil
	}

	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(task.ErrShareStopped)
	request := Request{
		Source: nativeSource([]string{t.TempDir()}),
		Relays: []relayprofile.Registration{
			{PublicURL: euURL, Authorization: relayset.StaticKey("")},
			{PublicURL: cnURL, Authorization: eligibilityAuthSource{eligible: &cnEligible}},
		},
		Diagnostics: stream.Sink(),
	}
	done := make(chan task.Completion[Result], 1)
	go func() { done <- Run(ctx, request, dependencies) }()

	wait, cancel := context.WithTimeout(ctx, testWaitTimeout)
	defer cancel()
	ready, err := dependencies.Controller.Ready(wait)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ready.Registrations.Candidates, []string{euURL}) {
		t.Fatalf("published candidates = %v, want [%s]", ready.Registrations.Candidates, euURL)
	}

	stop(task.ErrShareStopped)
	if result := awaitResult(t, done); result.Err != nil {
		t.Fatal(result.Err)
	}

	availMu.Lock()
	gotAvail := slices.Clone(availEvents)
	availMu.Unlock()
	for _, ev := range gotAvail {
		if ev.EverReady && ev.Total != 1 {
			t.Fatalf("published availability flickered retired route count: %+v (all=%+v)", ev, gotAvail)
		}
	}
	if len(gotAvail) == 0 || !gotAvail[len(gotAvail)-1].EverReady || gotAvail[len(gotAvail)-1].Available != 1 || gotAvail[len(gotAvail)-1].Total != 1 {
		t.Fatalf("final availability = %+v, want EverReady Available=1 Total=1", gotAvail)
	}

	stream.Close()
	var retiredRelays []string
	for record := range stream.Records() {
		if record.Name() != "share_publication_retired_ineligible_routes" {
			continue
		}
		raw, err := record.Payload().Get("retired_relays").MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &retiredRelays); err != nil {
			t.Fatal(err)
		}
	}
	// Only the initial pre-ready status notification (Total=2, Available=0) should
	// fire before publication; the transient unfrozen EverReady notification is held.
	if got := prePublishStateNotifications.Load(); got > 1 {
		t.Fatalf("pre-publish StateChanged count = %d, want <= 1 (unfrozen EverReady leaked)", got)
	}
	if !slices.Equal(retiredRelays, []string{cnMount}) {
		t.Fatalf("retired ineligible diagnostic = %v, want [%s]", retiredRelays, cnMount)
	}
}

func TestPublicationAvailabilityGateReleaseUsesFrozenSnapshotWithoutCallback(t *testing.T) {
	var gate publicationAvailabilityGate
	var emitted []relayset.SenderAvailability
	var notifications int
	emit := func(v relayset.SenderAvailability) { emitted = append(emitted, v) }
	notify := func() { notifications++ }

	pre := relayset.SenderAvailability{Available: 0, Total: 2, EverReady: false}
	gate.observe(relayset.SenderStatus{Availability: pre}, true, true, notify, emit)
	unfrozen := relayset.SenderAvailability{Available: 1, Total: 2, EverReady: true}
	gate.observe(relayset.SenderStatus{Availability: unfrozen}, true, true, notify, emit)
	if notifications != 1 || len(emitted) != 1 || emitted[0] != pre {
		t.Fatalf("before release: notifications=%d emitted=%+v", notifications, emitted)
	}

	seqBefore := gate.sequence()
	frozen := relayset.SenderAvailability{Available: 1, Total: 1, EverReady: true}
	// Even if FreezeRegistrations did not fire ObserveStatus, release emits frozen current.
	gate.release(seqBefore, frozen, emit)
	if len(emitted) != 2 || emitted[1] != frozen {
		t.Fatalf("after release without callback: emitted=%+v, want [pre frozen]", emitted)
	}
}
