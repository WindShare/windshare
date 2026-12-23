package turnsession

import (
	"context"
	"sync"
	"testing"
	"time"

	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func testCredential(id string, expiresAt time.Time) turngrant.Credential {
	return turngrant.Credential{ServiceID: id, URLs: []string{"turn:local"}, Username: "u", Password: "p", ExpiresAt: expiresAt}
}

func TestFullGrantFreshnessPreservesOutstandingOffer(t *testing.T) {
	now := time.Unix(100, 0)
	issued := 0
	provider := issueFunc(func(_ context.Context, request turngrant.IssueRequest) turngrant.IssueResult {
		if request.CanReuse("home") {
			return turngrant.IssueResult{Status: p.TURNOK, Retained: []string{"home"}}
		}
		issued++
		return turngrant.IssueResult{Status: p.TURNOK, Credentials: []turngrant.Credential{testCredential("home", now.Add(time.Minute))}}
	})
	sender := NewSender(turngrant.Trace{}, provider, func() time.Time { return now })
	defer sender.Close()
	demand := p.TURNDemand{RequestID: 1, Mode: p.TURNAll}
	original := sender.resolve(t.Context(), demand).Grants[0]
	now = now.Add(44 * time.Second)
	retained := sender.resolve(t.Context(), demand)
	if issued != 1 || retained.Grants[0].GrantID != original.GrantID || retained.Grants[0].ValidForMS != 16000 {
		t.Fatal("still-fresh grant was reissued or its original expiry moved")
	}
	now = now.Add(time.Second)
	fresh := sender.resolve(t.Context(), demand)
	if issued != 2 || fresh.Grants[0].GrantID == original.GrantID {
		t.Fatal("near-expiry grant advertised instead of renewing")
	}
	if old, ok := sender.Lookup(original.GrantID); !ok || old.ValidForMS != 15000 {
		t.Fatal("outstanding offer lost its original authorization")
	}
	now = now.Add(15 * time.Second)
	if _, ok := sender.Lookup(original.GrantID); ok {
		t.Fatal("expired authorization accepted")
	}
}

func TestConcurrentFullAndTargetedRenewalKeepTheOutstandingOffer(t *testing.T) {
	now := time.Unix(100, 0)
	targetStarted, finishTarget := make(chan struct{}), make(chan struct{})
	provider := issueFunc(func(_ context.Context, request turngrant.IssueRequest) turngrant.IssueResult {
		if len(request.ServiceIDs) != 0 {
			close(targetStarted)
			<-finishTarget
		}
		return turngrant.IssueResult{Status: p.TURNOK, Credentials: []turngrant.Credential{testCredential("home", now.Add(time.Minute))}}
	})
	sender := NewSender(turngrant.Trace{}, provider, func() time.Time { return now })
	defer sender.Close()
	full := p.TURNDemand{RequestID: 1, Mode: p.TURNAll}
	original := sender.resolve(t.Context(), full).Grants[0]
	now = now.Add(45 * time.Second)
	renewed := make(chan p.TURNGrants, 1)
	go func() {
		renewed <- sender.resolve(t.Context(), p.TURNDemand{RequestID: 2, Mode: p.TURNAll, ServiceIDs: []string{"home"}})
	}()
	<-targetStarted
	escalated := sender.resolve(t.Context(), full).Grants[0]
	close(finishTarget)
	refresh := <-renewed
	if len(refresh.Grants) != 1 || refresh.Grants[0].GrantID != escalated.GrantID || escalated.GrantID == original.GrantID {
		t.Fatal("concurrent renewal rotated the same service twice")
	}
	if _, ok := sender.Lookup(original.GrantID); !ok {
		t.Fatal("concurrent renewal invalidated a live outstanding offer")
	}
}

func TestGrantExpiryDuringIssuancePreservesUsableReplies(t *testing.T) {
	for _, tc := range []struct {
		name string
		more []turngrant.Credential
		want p.TURNStatus
	}{
		{"only source", nil, p.TURNRetryLater},
		{"another succeeds", []turngrant.Credential{testCredential("other", time.Time{})}, p.TURNPartialRetryable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			provider := issueFunc(func(_ context.Context, r turngrant.IssueRequest) turngrant.IssueResult {
				if !r.CanReuse("home") {
					return turngrant.IssueResult{Status: p.TURNOK, Credentials: []turngrant.Credential{testCredential("home", now.Add(time.Minute))}}
				}
				now = now.Add(time.Minute)
				return turngrant.IssueResult{Status: p.TURNOK, Retained: []string{"home"}, Credentials: tc.more}
			})
			sender := NewSender(turngrant.Trace{}, provider, func() time.Time { return now })
			defer sender.Close()
			demand := p.TURNDemand{RequestID: 1, Mode: p.TURNAll}
			_ = sender.resolve(t.Context(), demand)
			got := sender.resolve(t.Context(), demand)
			if got.Status != tc.want || len(got.Grants) != len(tc.more) {
				t.Fatal("lost the still-usable grant or the retry signal")
			}
			if len(got.Grants) != 0 && got.Grants[0].ServiceID != "other" {
				t.Fatal("expired grant advertised")
			}
		})
	}
}

func TestSenderLifetimeConversionKeepsOnlyExplicitStaticCredentials(t *testing.T) {
	now := time.Unix(100, 0)
	provider := issueFunc(func(context.Context, turngrant.IssueRequest) turngrant.IssueResult {
		return turngrant.IssueResult{Status: p.TURNOK, Credentials: []turngrant.Credential{
			testCredential("expired", now.Add(-time.Second)), testCredential("sub-millisecond", now.Add(time.Nanosecond)), testCredential("static", time.Time{}),
		}}
	})
	sender := NewSender(turngrant.Trace{}, provider, func() time.Time { return now })
	defer sender.Close()
	got := sender.resolve(t.Context(), p.TURNDemand{RequestID: 1, Mode: p.TURNAll})
	if got.Status != p.TURNPartialRetryable || len(got.Grants) != 1 || got.Grants[0].ServiceID != "static" || got.Grants[0].ValidForMS != 0 || len(sender.grants.issued) != 1 {
		t.Fatal("unrepresentable lifetime reached the wire or cache")
	}
	now = now.Add(48 * time.Hour)
	if _, ok := sender.Lookup(got.Grants[0].GrantID); !ok {
		t.Fatal("explicit static credential expired")
	}
}

func TestAcquireAfterConcurrentRotationInstallsFreshCredentialAndClearsPending(t *testing.T) {
	for _, tc := range []struct {
		name         string
		invalidateG1 func(s *Sender, g1 p.TURNGrant, advance func(time.Duration))
	}{
		{
			name: "renewal window",
			invalidateG1: func(_ *Sender, _ p.TURNGrant, advance func(time.Duration)) {
				advance(45 * time.Second)
			},
		},
		{
			name: "negotiation replacement",
			invalidateG1: func(s *Sender, g1 p.TURNGrant, advance func(time.Duration)) {
				s.RecordNegotiation(g1.GrantID, false)
				advance(refreshInterval)
				rebound := s.resolve(t.Context(), p.TURNDemand{RequestID: 10, Mode: p.TURNParallel, ServiceIDs: []string{"home"}}).Grants[0]
				s.RecordNegotiation(rebound.GrantID, false)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &testClock{now: time.Unix(100, 0)}

			demandBStarted := make(chan struct{})
			resumeDemandB := make(chan struct{})
			fetches := 0
			provider := issueFunc(func(ctx context.Context, r turngrant.IssueRequest) turngrant.IssueResult {
				if r.Mode == p.TURNAll && len(r.ServiceIDs) == 0 && fetches == 0 {
					close(demandBStarted)
					<-resumeDemandB
				}
				if r.CanReuse("home") {
					return turngrant.IssueResult{Status: p.TURNOK, Retained: []string{"home"}}
				}
				cred, err := r.Session.Acquire(ctx, "home", func() (turngrant.Credential, error) {
					fetches++
					c := testCredential("home", clock.Now().Add(time.Minute))
					c.Password = "p" + string(rune('0'+fetches))
					return c, nil
				})
				if err != nil {
					return turngrant.IssueResult{Status: p.TURNRetryLater}
				}
				return turngrant.IssueResult{Status: p.TURNOK, Credentials: []turngrant.Credential{cred}}
			})

			sender := NewSender(turngrant.Trace{}, provider, clock.Now)
			defer sender.Close()

			demandBResult := make(chan p.TURNGrants, 1)
			go func() {
				demandBResult <- sender.resolve(t.Context(), p.TURNDemand{RequestID: 2, Mode: p.TURNAll})
			}()
			<-demandBStarted

			// Demand A rotates state.latest from zero -> G1 while Demand B is in flight with prior=zero.
			demandA := sender.resolve(t.Context(), p.TURNDemand{RequestID: 1, Mode: p.TURNParallel})
			if demandA.Status != p.TURNOK || len(demandA.Grants) != 1 {
				t.Fatalf("demand A failed: %+v", demandA)
			}
			tc.invalidateG1(sender, demandA.Grants[0], clock.Advance)

			// Demand B now calls Acquire, fetches a brand-new credential C2, and publishes.
			close(resumeDemandB)
			demandB := <-demandBResult
			if demandB.Status != p.TURNOK || len(demandB.Grants) != 1 || demandB.Grants[0].Password != "p2" {
				t.Fatalf("demand B dropped freshly acquired credential: status=%v grants=%+v", demandB.Status, demandB.Grants)
			}
			if fetches != 2 {
				t.Fatalf("fetches = %d, want 2", fetches)
			}
			sender.grants.mu.Lock()
			leakedPending := sender.grants.services["home"].pending != nil
			sender.grants.mu.Unlock()
			if leakedPending {
				t.Fatal("pending call leaked after installing fresh credential")
			}

			// After C2 expires, a subsequent demand must fetch C3 instead of replaying a leaked pending call.
			clock.Advance(2 * time.Minute)
			demandC := sender.resolve(t.Context(), p.TURNDemand{RequestID: 3, Mode: p.TURNAll})
			if demandC.Status != p.TURNOK || len(demandC.Grants) != 1 || demandC.Grants[0].Password != "p3" {
				t.Fatalf("demand C failed after expiry (leaked pending call?): status=%v grants=%+v", demandC.Status, demandC.Grants)
			}
			if fetches != 3 {
				t.Fatalf("fetches = %d, want 3", fetches)
			}
		})
	}
}

func TestUnpublishedAcquiredCredentialDoesNotLeakPending(t *testing.T) {
	now := time.Unix(100, 0)
	fetches := 0
	omitFirst := true
	provider := issueFunc(func(ctx context.Context, r turngrant.IssueRequest) turngrant.IssueResult {
		cred, err := r.Session.Acquire(ctx, "home", func() (turngrant.Credential, error) {
			fetches++
			c := testCredential("home", now.Add(time.Minute))
			c.Password = "p" + string(rune('0'+fetches))
			return c, nil
		})
		if err != nil {
			return turngrant.IssueResult{Status: p.TURNRetryLater}
		}
		if omitFirst {
			omitFirst = false
			return turngrant.IssueResult{Status: p.TURNRetryLater}
		}
		return turngrant.IssueResult{Status: p.TURNOK, Credentials: []turngrant.Credential{cred}}
	})
	sender := NewSender(turngrant.Trace{}, provider, func() time.Time { return now })
	defer sender.Close()

	first := sender.resolve(t.Context(), p.TURNDemand{RequestID: 1, Mode: p.TURNAll})
	if first.Status != p.TURNRetryLater {
		t.Fatalf("first status = %v, want TURNRetryLater", first.Status)
	}
	sender.grants.mu.Lock()
	leakedPending := sender.grants.services["home"].pending != nil
	sender.grants.mu.Unlock()
	if leakedPending {
		t.Fatal("pending call leaked when provider omitted acquired credential")
	}

	now = now.Add(2 * time.Minute)
	second := sender.resolve(t.Context(), p.TURNDemand{RequestID: 2, Mode: p.TURNAll})
	if second.Status != p.TURNOK || len(second.Grants) != 1 || second.Grants[0].Password != "p2" {
		t.Fatalf("second demand reused leaked expired pending call: status=%v grants=%+v fetches=%d", second.Status, second.Grants, fetches)
	}
}

func TestDelayedPublishOfSharedCallDoesNotClobberNewerPendingCall(t *testing.T) {
	clock := &testClock{now: time.Unix(100, 0)}

	firstFetchDone := make(chan struct{})
	releaseFirstPublish := make(chan struct{})
	thirdFetchStarted := make(chan struct{})
	releaseThirdFetch := make(chan struct{})

	fetches := 0
	provider := issueFunc(func(ctx context.Context, r turngrant.IssueRequest) turngrant.IssueResult {
		cred, err := r.Session.Acquire(ctx, "home", func() (turngrant.Credential, error) {
			fetches++
			if fetches == 1 {
				c := testCredential("home", clock.Now().Add(time.Minute))
				c.Password = "p1"
				return c, nil
			}
			close(thirdFetchStarted)
			<-releaseThirdFetch
			c := testCredential("home", clock.Now().Add(time.Minute))
			c.Password = "p2"
			return c, nil
		})
		if err != nil {
			return turngrant.IssueResult{Status: p.TURNRetryLater}
		}
		if r.Mode == p.TURNParallel && len(r.ServiceIDs) == 0 {
			// Demand A owns call1; wait so Demand B joins call1 and publishes first,
			// and Demand C starts call2 before Demand A publishes.
			close(firstFetchDone)
			<-releaseFirstPublish
		}
		return turngrant.IssueResult{Status: p.TURNOK, Credentials: []turngrant.Credential{cred}}
	})

	sender := NewSender(turngrant.Trace{}, provider, clock.Now)
	defer sender.Close()

	demandAResult := make(chan p.TURNGrants, 1)
	go func() {
		demandAResult <- sender.resolve(t.Context(), p.TURNDemand{RequestID: 1, Mode: p.TURNParallel})
	}()
	<-firstFetchDone

	// Demand B joins call1 and installs G1 (clearing state.pending for call1).
	demandB := sender.resolve(t.Context(), p.TURNDemand{RequestID: 2, Mode: p.TURNAll})
	if demandB.Status != p.TURNOK || len(demandB.Grants) != 1 || demandB.Grants[0].Password != "p1" {
		t.Fatalf("demand B failed: %+v", demandB)
	}

	// G1 enters its renewal window; Demand C starts a brand-new call2.
	clock.Advance(45 * time.Second)
	demandCResult := make(chan p.TURNGrants, 1)
	go func() {
		demandCResult <- sender.resolve(t.Context(), p.TURNDemand{RequestID: 3, Mode: p.TURNAll})
	}()
	<-thirdFetchStarted

	sender.grants.mu.Lock()
	call2 := sender.grants.services["home"].pending
	sender.grants.mu.Unlock()
	if call2 == nil {
		t.Fatal("expected call2 to be pending")
	}

	// Demand A now finishes publish for the older call1; it must not clobber call2.
	close(releaseFirstPublish)
	<-demandAResult

	sender.grants.mu.Lock()
	stillCall2 := sender.grants.services["home"].pending == call2
	sender.grants.mu.Unlock()
	if !stillCall2 {
		t.Fatal("delayed publish of call1 clobbered newer in-flight call2")
	}

	close(releaseThirdFetch)
	demandC := <-demandCResult
	if demandC.Status != p.TURNOK || len(demandC.Grants) != 1 || demandC.Grants[0].Password != "p2" {
		t.Fatalf("demand C failed: %+v", demandC)
	}
	if fetches != 2 {
		t.Fatalf("fetches = %d, want 2", fetches)
	}
	sender.grants.mu.Lock()
	pendingAfter := sender.grants.services["home"].pending
	sender.grants.mu.Unlock()
	if pendingAfter != nil {
		t.Fatal("pending call2 not cleared after publish")
	}
}

func TestCanceledJoinerFallbackDoesNotClearInFlightPendingCall(t *testing.T) {
	now := time.Unix(100, 0)
	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	fetches := 0

	provider := issueFunc(func(ctx context.Context, r turngrant.IssueRequest) turngrant.IssueResult {
		cred, err := r.Session.Acquire(ctx, "home", func() (turngrant.Credential, error) {
			fetches++
			close(fetchStarted)
			<-releaseFetch
			c := testCredential("home", now.Add(time.Minute))
			c.Password = "p1"
			return c, nil
		})
		if err != nil {
			// Simulate a provider returning a fallback credential after a canceled join.
			return turngrant.IssueResult{
				Status:      p.TURNOK,
				Credentials: []turngrant.Credential{testCredential("home", now.Add(-time.Second))},
			}
		}
		return turngrant.IssueResult{Status: p.TURNOK, Credentials: []turngrant.Credential{cred}}
	})

	sender := NewSender(turngrant.Trace{}, provider, func() time.Time { return now })
	defer sender.Close()

	demandAResult := make(chan p.TURNGrants, 1)
	go func() {
		demandAResult <- sender.resolve(t.Context(), p.TURNDemand{RequestID: 1, Mode: p.TURNParallel})
	}()
	<-fetchStarted

	sender.grants.mu.Lock()
	inFlight := sender.grants.services["home"].pending
	sender.grants.mu.Unlock()
	if inFlight == nil {
		t.Fatal("expected in-flight pending call")
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	demandB := sender.resolve(canceledCtx, p.TURNDemand{RequestID: 2, Mode: p.TURNAll})
	if demandB.Status != p.TURNRetryLater {
		t.Fatalf("demand B status = %v, want TURNRetryLater", demandB.Status)
	}

	sender.grants.mu.Lock()
	stillInFlight := sender.grants.services["home"].pending == inFlight
	sender.grants.mu.Unlock()
	if !stillInFlight {
		t.Fatal("canceled joiner fallback cleared owner's in-flight pending call")
	}

	close(releaseFetch)
	demandA := <-demandAResult
	if demandA.Status != p.TURNOK || len(demandA.Grants) != 1 || demandA.Grants[0].Password != "p1" {
		t.Fatalf("demand A failed: %+v", demandA)
	}
	if fetches != 1 {
		t.Fatalf("fetches = %d, want 1", fetches)
	}
	sender.grants.mu.Lock()
	pendingAfter := sender.grants.services["home"].pending
	sender.grants.mu.Unlock()
	if pendingAfter != nil {
		t.Fatal("pending call not cleared after owner published")
	}
}
