package networkruntime

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestNodeHealthCountsFixedWindowsAndHonorsExplicitExtensions(t *testing.T) {
	var health nodeHealth
	start := time.Now()
	fail := func(elapsed, retry time.Duration) (healthEntry, relayplan.CooldownReason) {
		now := start.Add(elapsed)
		a := relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.WebSocketDialError{StatusCode: http.StatusServiceUnavailable}}
		if retry > 0 {
			a.ServerRetryAt = now.Add(retry)
		}
		return health.RecordAttempt("a", 1, 1, now, a)
	}
	first, changed := fail(0, time.Minute)
	if changed != relayplan.CooldownServerBackoff || first.failures != 1 || first.CooldownUntil.Sub(start) != 15*time.Second {
		t.Fatal(first)
	}
	extension, changed := fail(9*time.Second, time.Minute)
	if changed != relayplan.CooldownServerBackoff || extension.failures != 1 || extension.lastCountedAt != start || extension.CooldownUntil != first.CooldownUntil {
		t.Fatal(extension)
	}
	if _, changed = fail(9*time.Second, 30*time.Second); changed != relayplan.CooldownNone {
		t.Fatal("duplicate extended local backoff")
	}
	second, changed := fail(10*time.Second, 0)
	if changed != relayplan.CooldownServerBackoff || second.failures != 2 || second.CooldownUntil.Sub(start) != 40*time.Second || second.ServerRetryAt != extension.ServerRetryAt {
		t.Fatal(second)
	}
	// The server deadline is later than both the last count and local cooldown.
	next, _ := fail(extension.ServerRetryAt.Sub(start)+failureDecay-time.Nanosecond, 0)
	if next.failures != 3 {
		t.Fatal("premature decay", next)
	}
	reset, _ := fail(next.CooldownUntil.Sub(start)+failureDecay, 0)
	if reset.failures != 1 || reset.CooldownUntil.Sub(reset.At) != 15*time.Second {
		t.Fatal("missing decay", reset)
	}
}

func TestServerDeadlineOutlivesRegistrationHistory(t *testing.T) {
	r := fixtureRuntime(t)
	now := r.now()
	r.now = func() time.Time { return now }
	first, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
	if err != nil {
		t.Fatal(err)
	}
	defer first.ReleaseAuthorization()
	node := first.Plan.Network[0]
	until := now.Add(time.Hour)
	observe := r.Observer(first, diagnostics.Sink{})
	observe(node.URL, relayset.Attempt{State: relayset.AttemptStarted})
	observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, ServerRetryAt: until,
		Failure: &relayv2.WebSocketDialError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Hour}})

	now = now.Add(relayplan.ObservationAge + time.Second)
	next, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
	if err != nil {
		t.Fatal(err)
	}
	defer next.ReleaseAuthorization()
	if got := r.ServerRetryAt(node.Identity); !got.Equal(until) {
		t.Fatalf("registration deadline after history expiry = %v, want %v", got, until)
	}
	if c := next.Plan.Network[0]; c.Identity != node.Identity || !c.ServerRetryAt.Equal(until) || c.HistoryState() != "unmeasured" {
		t.Fatalf("new share should retain only the server deadline: %+v", c)
	}
	now = until
	if len(r.health.Snapshot(r.generation(), now)) != 0 || !r.ServerRetryAt(node.Identity).IsZero() {
		t.Fatal("expired server deadline retained a stale observation")
	}
}

func TestHealthBackoffLaddersAndSuccessfulPark(t *testing.T) {
	now := time.Now()
	hint, _ := networkendpoint.WebSocketBaseHint("https://relay.example/v2/ws")
	for _, tc := range []struct {
		failure error
		reason  relayplan.CooldownReason
		seconds []int
	}{
		{context.DeadlineExceeded, relayplan.CooldownTransportFailure, []int{0, 15, 30, 60, 120, 120}},
		{&relayv2.WebSocketRouteError{BaseHint: hint}, relayplan.CooldownNodeRejected, []int{60, 120, 300, 300}},
		{&relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{StatusCode: 429}}, relayplan.CooldownServerBackoff, []int{15, 30, 60, 120, 120}},
	} {
		var h nodeHealth
		for i, seconds := range tc.seconds {
			at := now.Add(time.Duration(i) * failureCountWindow)
			e, changed := h.RecordAttempt("node", 1, 1, at, relayset.Attempt{State: relayset.AttemptFailed, Failure: tc.failure})
			if e.failures != i+1 || (changed == tc.reason) != (seconds > 0) || e.Admitted {
				t.Fatal(e)
			}
			if seconds > 0 && (e.CooldownUntil.Sub(at) != time.Duration(seconds)*time.Second || e.CooldownReason != tc.reason) {
				t.Fatal(e)
			}
		}
		at := now.Add(time.Duration(len(tc.seconds)) * failureCountWindow)
		server := at.Add(time.Minute)
		h.RecordAttempt("node", 1, 1, at, relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.WebSocketDialError{StatusCode: 503}, ServerRetryAt: server})
		e, _ := h.RecordAttempt("node", 1, 1, at, relayset.Attempt{State: relayset.AttemptParked, Duration: time.Second, HandshakeDuration: 20 * time.Millisecond})
		if !e.Admitted || e.Duration != 20*time.Millisecond || e.failures != 0 || !e.CooldownUntil.IsZero() || e.ServerRetryAt != server {
			t.Fatal(e)
		}
	}
}

func TestRefusalScopeAndHealthRetention(t *testing.T) {
	var h nodeHealth
	now := time.Now()
	for _, err := range []error{nil, context.Canceled, relayset.ErrStopped, relayv2.ErrProtocol, &relayset.AuthorizationError{State: relayset.AuthorizationDenied},
		&relayv2.WebSocketDialError{StatusCode: 403}, &relayv2.WebSocketDialError{StatusCode: 404},
		&relayv2.RelayError{Code: v2.ErrorAccessDenied}, &relayv2.RelayError{Code: v2.ErrorInvalidProof},
		&relayv2.RelayError{Code: v2.ErrorAdmission}, &relayv2.RelayError{Code: v2.ErrorAccessUnavailable, RetryAfter: time.Second}} {
		h.RecordAttempt("ignored", 1, 1, now, relayset.Attempt{State: relayset.AttemptFailed, Failure: errors.Join(err), ServerRetryAt: now.Add(time.Minute)})
	}
	if len(h.Snapshot(1, now)) != 0 {
		t.Fatal("share refusal poisoned node health")
	}
	for i := range nodedirectory.MaximumNodes + 1 {
		h.RecordAttempt(fmt.Sprint(i), 1, 1, now.Add(time.Duration(i)), relayset.Attempt{State: relayset.AttemptSucceeded})
	}
	if entries := h.Snapshot(1, now); len(entries) != nodedirectory.MaximumNodes {
		t.Fatal(len(entries))
	}
	if _, ok := h.entries["0"]; ok {
		t.Fatal("oldest node not evicted")
	}
	if len(h.Snapshot(1, now.Add(relayplan.ObservationAge+time.Second))) != 0 {
		t.Fatal("stale entries survived")
	}
}

type monitorSource struct{ state networkstate.State }

func (s *monitorSource) Snapshot(context.Context) (networkstate.State, error) { return s.state, nil }

func TestConfiguredSharesOnlyDeadlinesWithNetworkCandidates(t *testing.T) {
	r := fixtureRuntime(t)
	source := &monitorSource{}
	now := r.now()
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{
		Source:   source,
		Debounce: time.Millisecond,
		Interval: time.Hour,
		Now:      func() time.Time { return now },
	})
	defer watcher.Close()
	r.watcher = watcher
	intent := relayprofile.Plan([]relayprofile.Candidate{{PublicURL: "https://own.example"}})
	selection, err := r.Plan(t.Context(), intent, "")
	if err != nil {
		t.Fatal(err)
	}
	node, configured := selection.Plan.Network[0], selection.Plan.Configured[0]
	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	observe := r.Observer(selection, stream.Sink())
	start := relayset.Attempt{State: relayset.AttemptStarted}
	observe(node.URL, start)
	observe(configured.URL, start)
	_, _, _ = r.watcher.Step(t.Context())
	fail := relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.WebSocketDialError{StatusCode: 503}, ServerRetryAt: now.Add(time.Minute)}
	observe(node.URL, fail)
	observe(configured.URL, fail)
	facts := r.health.Snapshot(r.generation(), now)
	if len(facts) != 2 || facts[0].Identity != node.Identity || facts[1].Identity != configured.Identity ||
		!facts[1].At.IsZero() || !facts[1].ServerRetryAt.Equal(fail.ServerRetryAt) {
		t.Fatal("bootstrap or configured scope", facts)
	}
	<-stream.Records()
	<-stream.Records()
	update := (<-stream.Records()).Payload()
	if update.Get("cooldown_reason").Text() != "server_backoff" || update.Get("http_status").Uint() != 503 || update.Get("consecutive_failures").Uint() != 1 || update.Get("server_retry_at").Text() == "" {
		t.Fatal(update)
	}
	if own := (<-stream.Records()).Payload(); own.Get("http_status").Uint() != 503 || own.Get("cooldown_reason").Present() {
		t.Fatal(own)
	}
	cooled, err := r.Plan(t.Context(), intent, "")
	if err != nil || !cooled.DiagnosticRecord().Payload().Get("cooldown_fallback").Bool() ||
		!cooled.Decision.Candidates[0].ServerRetryAt.Equal(fail.ServerRetryAt) || !cooled.Decision.Candidates[1].ServerRetryAt.Equal(fail.ServerRetryAt) {
		t.Fatal(cooled, err)
	}
	source.state.ResumeSequence++
	now = now.Add(time.Millisecond)
	_, _, _ = r.watcher.Step(t.Context())
	now = now.Add(time.Millisecond)
	_, _, _ = r.watcher.Step(t.Context())
	if r.generation() != 2 {
		t.Fatal("test failed to change networks")
	}
	observe(node.URL, relayset.Attempt{State: relayset.AttemptSucceeded})
	if facts := r.health.Snapshot(2, now); len(facts) != 2 || !facts[0].At.IsZero() || !facts[1].At.IsZero() {
		t.Fatal("late old success survived true network change")
	}
	observe(node.URL, start)
	observe(node.URL, relayset.Attempt{State: relayset.AttemptSucceeded, HandshakeDuration: time.Millisecond})
	r.health.Snapshot(1, now)
	if newFacts := r.health.Snapshot(2, now); len(newFacts) != 2 || newFacts[0].Duration != time.Millisecond || !newFacts[0].ServerRetryAt.Equal(fail.ServerRetryAt) {
		t.Fatal(newFacts)
	}
}

func TestDelayedCallbacksOnlyExtendDeadlinesBeyondTheLatestSample(t *testing.T) {
	var h nodeHealth
	start := time.Now()
	latest := start.Add(time.Second)
	h.RecordAttempt("node", 1, 1, latest, relayset.Attempt{State: relayset.AttemptSucceeded})
	fail := relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.WebSocketDialError{StatusCode: 503}}
	for _, elapsed := range []time.Duration{-time.Second, time.Millisecond, time.Second} {
		fail.ServerRetryAt = start.Add(elapsed)
		if _, change := h.RecordAttempt("node", 1, 1, start, fail); change != relayplan.CooldownNone {
			t.Fatalf("expired hint changed a newer success: %+v", fail)
		}
	}
	fail.ServerRetryAt = latest.Add(time.Minute)
	var workers sync.WaitGroup
	for i := range 16 {
		workers.Go(func() {
			attempt := fail
			attempt.ServerRetryAt = attempt.ServerRetryAt.Add(-time.Duration(i) * time.Millisecond)
			h.RecordAttempt("node", 1, 1, start, attempt)
			h.Snapshot(1, latest)
		})
	}
	workers.Wait()
	entry := h.Snapshot(1, latest)[0]
	if !entry.Admitted || entry.At != latest || entry.ServerRetryAt != fail.ServerRetryAt {
		t.Fatal(entry)
	}
	if fact := h.Snapshot(1, fail.ServerRetryAt)[0]; !fact.ServerRetryAt.IsZero() {
		t.Fatal(fact)
	}
}

func TestAttemptDiagnosticsDistinguishLocalReasonFromServerExtension(t *testing.T) {
	r := fixtureRuntime(t)
	now := r.now()
	r.now = func() time.Time { return now }
	selection, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
	if err != nil {
		t.Fatal(err)
	}
	node := selection.Plan.Network[0]
	stream, _ := diagnostics.NewStream(8, nil)
	defer stream.Close()
	observe := r.Observer(selection, stream.Sink())
	observe(node.URL, relayset.Attempt{State: relayset.AttemptStarted})
	<-stream.Records()
	hint, _ := networkendpoint.WebSocketBaseHint("https://relay.example/v2/ws")
	observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.WebSocketRouteError{BaseHint: hint}})
	<-stream.Records()
	now = now.Add(time.Second)
	hard := now.Add(30 * time.Second)
	observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.WebSocketDialError{StatusCode: 503}, ServerRetryAt: hard})
	if fields := (<-stream.Records()).Payload(); fields.Get("cooldown_reason").Text() != "server_backoff" || fields.Get("cooldown_ms").Uint() != 30000 {
		t.Fatal(fields)
	}
	now = hard
	if !r.ServerRetryAt(node.Identity).IsZero() {
		t.Fatal("admission retained an expired server deadline")
	}
	observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: context.DeadlineExceeded})
	if fields := (<-stream.Records()).Payload(); fields.Get("server_retry_at").Present() {
		t.Fatal(fields)
	}
}

func TestDiagnosticRecordsIncludeReadableAttemptStatesPlanTimingsAndAdmissionReason(t *testing.T) {
	r := fixtureRuntime(t)
	intent := relayprofile.Plan([]relayprofile.Candidate{{PublicURL: "https://own.example"}})
	initial, err := r.Plan(t.Context(), intent, "")
	if err != nil {
		t.Fatal(err)
	}
	node := initial.Plan.Network[0]
	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	observe := r.Observer(initial, stream.Sink())
	states := []struct {
		state relayset.AttemptState
		name  string
	}{
		{relayset.AttemptStarted, "started"},
		{relayset.AttemptStage, "stage"},
		{relayset.AttemptAuthorization, "authorization"},
		{relayset.AttemptWaiting, "waiting"},
		{relayset.AttemptParked, "parked"},
		{relayset.AttemptSucceeded, "succeeded"},
		{relayset.AttemptFailed, "failed"},
	}
	for _, tc := range states {
		attempt := relayset.Attempt{State: tc.state}
		if tc.state == relayset.AttemptSucceeded {
			attempt.HandshakeDuration = 145 * time.Millisecond
		}
		observe(node.URL, attempt)
		record := <-stream.Records()
		if got := record.Payload().Get("state").Text(); got != tc.name {
			t.Fatalf("attempt state %d emitted %q, want %q", tc.state, got, tc.name)
		}
	}
	// Record a fresh admitted sample so the next plan exposes observed_handshake_ms.
	observe(node.URL, relayset.Attempt{State: relayset.AttemptStarted})
	<-stream.Records()
	observe(node.URL, relayset.Attempt{State: relayset.AttemptSucceeded, HandshakeDuration: 145 * time.Millisecond})
	<-stream.Records()

	planned, err := r.Plan(t.Context(), intent, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := planned.DiagnosticRecord().Payload().Get("initial_candidates").MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var candidates []struct {
		Endpoint            string `json:"endpoint"`
		Configured          bool   `json:"configured"`
		Tier                string `json:"tier"`
		Zone                string `json:"zone"`
		Verified            *bool  `json:"verified"`
		IPLiteral           *bool  `json:"ip_literal"`
		Observation         string `json:"observation"`
		ObservedHandshakeMS string `json:"observed_handshake_ms"`
	}
	if err := json.Unmarshal(raw, &candidates); err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 || !candidates[0].Configured || candidates[0].Tier != "" || candidates[0].Observation != "" ||
		candidates[0].ObservedHandshakeMS != "" || candidates[0].Verified != nil || candidates[0].IPLiteral != nil {
		t.Fatalf("configured candidate carried network diagnostics: %+v", candidates)
	}
	if candidates[1].Endpoint != node.URL || candidates[1].Tier != string(relayplan.TierOfficialActive) ||
		candidates[1].Observation != "admitted" || candidates[1].ObservedHandshakeMS != "145" ||
		candidates[1].Verified != nil || candidates[1].IPLiteral != nil {
		t.Fatalf("directory candidate diagnostics mismatch: %+v", candidates[1])
	}

	retryAt := r.now().Add(time.Minute)
	standbyPlan := Selection{
		Plan: relayplan.Plan{
			Standby: []relayplan.Candidate{
				{URL: "https://cn2.example", Alias: "cn2", Source: relayplan.Official, Zone: "cn"},
				{URL: "https://canary.example", Alias: "c1", Source: relayplan.Official, Zone: "global", Canary: true},
				{URL: "https://peer.example", Source: relayplan.Community, Verified: true},
				{URL: "https://198.51.100.10", Source: relayplan.Community, IPLiteral: true, ServerRetryAt: retryAt},
			},
		},
	}
	rawStandby, err := standbyPlan.DiagnosticRecord().Payload().Get("standby_relays").MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var standby []struct {
		Endpoint      string `json:"endpoint"`
		Alias         string `json:"alias"`
		Source        string `json:"source"`
		Tier          string `json:"tier"`
		Zone          string `json:"zone"`
		Verified      *bool  `json:"verified"`
		IPLiteral     *bool  `json:"ip_literal"`
		Observation   string `json:"observation"`
		ServerRetryAt string `json:"server_retry_at"`
	}
	if err := json.Unmarshal(rawStandby, &standby); err != nil {
		t.Fatal(err)
	}
	if len(standby) != 4 ||
		standby[0].Endpoint != "https://cn2.example" || standby[0].Tier != string(relayplan.TierOfficialActive) || standby[0].Zone != "cn" || standby[0].Verified != nil || standby[0].IPLiteral != nil ||
		standby[1].Endpoint != "https://canary.example" || standby[1].Tier != string(relayplan.TierOfficialCanary) || standby[1].Alias != "c1" ||
		standby[2].Endpoint != "https://peer.example" || standby[2].Tier != string(relayplan.TierCommunityNamed) || standby[2].Verified == nil || !*standby[2].Verified || standby[2].IPLiteral == nil || *standby[2].IPLiteral ||
		standby[3].Endpoint != "https://198.51.100.10" || standby[3].Tier != string(relayplan.TierCommunityIPLiteralDeferred) || standby[3].Verified == nil || *standby[3].Verified || standby[3].IPLiteral == nil || !*standby[3].IPLiteral || standby[3].ServerRetryAt == "" {
		t.Fatalf("unexpected standby_relays diagnostics: %s", rawStandby)
	}

	admission := AdmissionRecord(relayset.Admission{
		Endpoint: node.URL, Primary: "https://primary.example",
		State: relayset.AdmissionParked, Reason: relayset.AdmissionReasonBackupNotChosen, Count: 1,
	})
	if admission.Payload().Get("reason").Text() != relayset.AdmissionReasonBackupNotChosen {
		t.Fatalf("admission record lost reason: %+v", admission.Payload())
	}

	fallback := FallbackRecord(relayset.Fallback{
		Reason: relayset.FallbackReasonWaveFallback,
		Tier:   relayplan.TierOfficialCanary,
		Active: []string{"https://active.example"},
		Next:   []string{"https://canary.example"},
	})
	if fallback.Name() != "network_relay_fallback" {
		t.Fatalf("fallback record name = %q", fallback.Name())
	}
	if fallback.Payload().Get("reason").Text() != string(relayset.FallbackReasonWaveFallback) ||
		fallback.Payload().Get("next_tier").Text() != string(relayplan.TierOfficialCanary) {
		t.Fatalf("fallback record lost reason or tier: %+v", fallback.Payload())
	}
	rawActive, err := fallback.Payload().Get("active_relays").MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	rawCanaries, err := fallback.Payload().Get("next_relays").MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(rawActive) != `["https://active.example"]` || string(rawCanaries) != `["https://canary.example"]` {
		t.Fatalf("unexpected fallback payload: active=%s canaries=%s", rawActive, rawCanaries)
	}
}

func TestObserverTriggersDirectoryRefreshOnlyWhileFailedNodeIsSchedulable(t *testing.T) {
	data, err := os.ReadFile("../../../testdata/network/directory.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Now     time.Time
		Roots   []struct{ ID, Key string }
		Entries []struct {
			Name     string
			Envelope json.RawMessage
		}
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	byName := make(map[string][]byte, len(fixture.Entries))
	for _, entry := range fixture.Entries {
		byName[entry.Name] = entry.Envelope
	}
	key, err := base64.RawURLEncoding.DecodeString(fixture.Roots[0].Key)
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		now := func() time.Time { return fixture.Now.Add(time.Since(start)) }
		r, err := New(nil, now, "", diagnostics.Sink{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		var calls atomic.Int32
		var nextEnvelope atomic.Value
		nextEnvelope.Store(byName["valid"])
		r.directory, err = networkdirectory.New(networkdirectory.Config{
			Network:  "test",
			Roots:    []nodedirectory.Root{{ID: fixture.Roots[0].ID, Key: ed25519.PublicKey(key)}},
			Embedded: byName["valid"],
			Mirrors:  []string{"https://mirror.example/directory"},
			Now:      now,
			Fetch: func(*http.Request) ([]byte, error) {
				calls.Add(1)
				return nextEnvelope.Load().([]byte), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatalf("startup refresh calls = %d, want 1", calls.Load())
		}

		selection, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
		if err != nil || len(selection.Plan.Network) != 1 {
			t.Fatalf("Plan = (%+v, %v)", selection.Plan, err)
		}
		node := selection.Plan.Network[0]
		observe := r.Observer(selection, diagnostics.Sink{})
		unavailable := &relayv2.RelayError{Code: v2.ErrorAccessUnavailable, RetryAfter: time.Second}

		// Non-failed stages, resume attempts, and other failure codes must not trigger a directory refresh.
		observe(node.URL, relayset.Attempt{State: relayset.AttemptStage, Failure: unavailable})
		observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Resume: true, Failure: unavailable})
		observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.RelayError{Code: v2.ErrorAccessDenied}})
		observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.WebSocketDialError{StatusCode: http.StatusServiceUnavailable}})
		time.Sleep(networkdirectory.MinimumBackoff)
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatalf("ignored attempt types triggered refresh: calls=%d", calls.Load())
		}

		// A fresh AttemptFailed AccessUnavailable while the node is still Active triggers a refresh.
		nextEnvelope.Store(byName["draining"])
		observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: unavailable})
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("active-node refusal did not trigger refresh: calls=%d", calls.Load())
		}

		// Once the directory already marks this node Draining, further retries on the frozen share stop triggering refreshes.
		observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: unavailable})
		time.Sleep(networkdirectory.MaximumTriggerBackoff)
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("draining-node refusal still triggered refresh: calls=%d", calls.Load())
		}

		// Same when the node has been removed from the directory entirely.
		nextEnvelope.Store(byName["removed"])
		if err := r.directory.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 3 {
			t.Fatalf("explicit refresh calls = %d, want 3", calls.Load())
		}
		observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: unavailable})
		time.Sleep(networkdirectory.MaximumTriggerBackoff)
		synctest.Wait()
		if calls.Load() != 3 {
			t.Fatalf("removed-node refusal still triggered refresh: calls=%d", calls.Load())
		}
	})
}
