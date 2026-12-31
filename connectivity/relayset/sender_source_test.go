package relayset

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestCommunityStandbyRunsInOriginalShare(t *testing.T) {
	const coldHostname = "https://cold.example.net"
	const retry429 = 2 * time.Minute
	for _, tc := range []struct {
		name         string
		firstReady   bool
		busy         bool
		mixedStandby bool
		retry503     time.Duration
		sharedDelay  time.Duration
	}{
		{name: "429 and 503"},
		{name: "long Retry-After on both relays", retry503: 3 * time.Minute},
		{name: "another share deferred the second relay after planning", sharedDelay: retry429 / 2, retry503: retry429},
		{name: "verified IP before cold hostname", mixedStandby: true},
		{name: "local quota", busy: true},
		{name: "first ready while another registration is pending", firstReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				peers := []relayplan.Candidate{
					{URL: "https://a.example.org", Source: relayplan.Community, Verified: true, FailureDomain: "example.org"},
					{URL: "https://b.example.org", Source: relayplan.Community, Verified: true, FailureDomain: "example.org"},
					{URL: "https://c.example.org", Source: relayplan.Community, Verified: true, FailureDomain: "example.org"},
				}
				if tc.mixedStandby {
					peers[2] = relayplan.Candidate{URL: "https://1.1.1.1", Source: relayplan.Community, Verified: true}
					peers = append(peers, relayplan.Candidate{URL: coldHostname, Source: relayplan.Community})
				}
				plan, err := relayplan.Build(relayplan.Input{Now: start, Community: peers})
				if err != nil {
					t.Fatal(err)
				}
				admissions := NewNetworkAdmissions(plan, nil, func(identity string) time.Time {
					if tc.sharedDelay > 0 && identity == plan.Network[1].Identity {
						return start.Add(tc.sharedDelay)
					}
					return time.Time{}
				})
				var attempts, throttled, held, backupCalls atomic.Int32
				blocked := make(chan struct{})
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					if url == coldHostname {
						t.Error("started a cold probe before the verified standby could publish")
						return nil, context.DeadlineExceeded
					}
					if url == peers[2].URL {
						backupCalls.Add(1)
						if held.Load() != 0 {
							t.Error("failed handshakes kept their source slots")
						}
						return newEndpoint(), nil
					}
					if tc.firstReady {
						if url == peers[0].URL {
							return newEndpoint(), nil
						}
						return pendingStartupRegistration(), nil
					}
					dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
						attempts.Add(1)
						dialErr := &relayv2.WebSocketDialError{StatusCode: http.StatusServiceUnavailable, RetryAfter: tc.retry503}
						if url == peers[0].URL {
							throttled.Add(1)
							dialErr.StatusCode = http.StatusTooManyRequests
							dialErr.RetryAfter = retry429
						}
						return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: dialErr}
					}}
					l := newSenderRelayTestLifecycle(t, nil, dialer, nil)
					l.config.ObserveAttempt = func(a Attempt) {
						if tc.busy && a.State == AttemptFailed {
							t.Error("local quota counted as a failed attempt")
						}
					}
					l.config.Attempts = admissions.Control(url)
					l.config.ReserveSource = func() SourceReservation {
						if tc.busy {
							return SourceReservation{Changed: blocked}
						}
						held.Add(1)
						return SourceReservation{Release: func() { held.Add(-1) }}
					}
					return l, nil
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if err := set.WaitReady(ctx); err != nil || time.Since(start) != 0 {
					t.Fatalf("ready after %v: %v", time.Since(start), err)
				}
				frozen := set.FreezeRegistrations(nil)
				wantAttempts := int32(2)
				if tc.sharedDelay > 0 {
					wantAttempts--
				}
				if !tc.busy && !tc.firstReady && attempts.Load() != wantAttempts {
					t.Fatalf("standby started after %d attempts", attempts.Load())
				}
				set.Wake()
				synctest.Wait()
				if tc.firstReady {
					if set.ReadyRelayURL() != peers[0].URL || backupCalls.Load() != 0 || slices.Contains(frozen.Candidates, peers[2].URL) {
						t.Fatalf("standby leaked into successful startup: %+v", frozen)
					}
					return
				}
				if backupCalls.Load() != 1 || set.ReadyRelayURL() != peers[2].URL || !slices.Contains(frozen.Candidates, peers[2].URL) {
					t.Fatalf("standby did not publish: %+v", frozen)
				}
				if tc.busy && attempts.Load() != 0 {
					t.Fatal("local quota spent a handshake")
				}
				if !tc.busy && throttled.Load() != 1 {
					t.Fatal("wake bypassed the server deadline")
				}
				secondDelay := tc.retry503
				if tc.sharedDelay > 0 {
					secondDelay = tc.sharedDelay
				}
				if secondDelay > 0 {
					time.Sleep(min(retry429, secondDelay) - time.Nanosecond)
					synctest.Wait()
					if got := attempts.Load(); got != wantAttempts {
						t.Fatalf("got %d attempts before either deadline expired", got)
					}
				}
				if tc.sharedDelay > 0 {
					time.Sleep(time.Nanosecond)
					synctest.Wait()
					if time.Since(start) != tc.sharedDelay || attempts.Load() != wantAttempts+1 || throttled.Load() != 1 {
						t.Fatalf("shared deadline: elapsed=%v attempts=%d registrations=%+v", time.Since(start), attempts.Load(), set.Registrations())
					}
				}
				if !slices.Equal(frozen.Candidates, set.Registrations().Candidates) {
					t.Fatal("wake changed published candidates")
				}
			})
		})
	}
}

func TestSourceSlotSurvivesHandshakeUntilRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		changed := make(chan struct{})
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return NewSenderConnection(&senderRelayTestEndpoint{}), nil
		}}
		l := newSenderRelayTestLifecycle(t, nil, dialer, nil)
		defer l.StopRecovery()
		var reserved, released int
		l.config.ReserveSource = func() SourceReservation {
			reserved++
			if reserved == 1 {
				return SourceReservation{Changed: changed}
			}
			return SourceReservation{Release: func() { released++ }}
		}
		done := make(chan error, 1)
		go func() { done <- l.WaitReady(t.Context()) }()
		synctest.Wait()
		if calls, _ := dialer.Snapshot(); len(calls) != 0 {
			t.Fatal("dialed before a source slot opened")
		}
		close(changed)
		if err := <-done; err != nil || reserved != 2 || released != 0 {
			t.Fatalf("ready: %v, acquisitions=%d releases=%d", err, reserved, released)
		}
		old, err := l.detachForRecovery()
		if err != nil {
			t.Fatal(err)
		}
		l.retireConnection(old)
		if released != 1 {
			t.Fatalf("release count: %d", released)
		}
	})
}

func TestNetworkWakeRechecksSourceWithoutSpendingResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return NewSenderConnection(&senderRelayTestEndpoint{}), nil
		}}
		l := newSenderRelayTestLifecycle(t, &senderRelayTestEndpoint{}, dialer, nil)
		defer l.StopRecovery()
		l.config.Controls = &SenderControls{}
		blocked := make(chan struct{})
		const backoff = 15 * time.Second
		var checks atomic.Int32
		controlIdle := func() bool {
			controls := l.config.Controls
			controls.mu.Lock()
			defer controls.mu.Unlock()
			return len(controls.windows) == 0
		}
		l.config.ReserveSource = func() SourceReservation {
			switch checks.Add(1) {
			case 1:
				return SourceReservation{Changed: blocked}
			case 2:
				return SourceReservation{Failure: errors.New("offline"), RetryAfter: backoff}
			default:
				return SourceReservation{Release: func() {}}
			}
		}
		l.config.ObserveAttempt = func(a Attempt) {
			if a.State == AttemptFailed || !a.Resume {
				t.Errorf("source wait changed registration state: %+v", a)
			}
		}
		done := make(chan error, 1)
		go func() { done <- l.recover(t.Context()) }()
		synctest.Wait()
		if checks.Load() != 1 || !controlIdle() {
			t.Fatal("quota wait kept a resume reservation")
		}
		l.Wake()
		synctest.Wait()
		if checks.Load() != 2 || !controlIdle() {
			t.Fatal("network wake failed to retry or probe backoff kept a resume reservation")
		}
		time.Sleep(backoff - time.Nanosecond)
		if calls, _ := dialer.Snapshot(); len(calls) != 0 {
			t.Fatal("unverified source reached the dialer")
		}
		time.Sleep(time.Nanosecond)
		if err := <-done; err != nil || checks.Load() != 3 {
			t.Fatalf("recovery failed after source refresh: %v, checks=%d", err, checks.Load())
		}
		if calls, _ := dialer.Snapshot(); len(calls) != 1 || calls[0].Init != l.resume {
			t.Fatal("recovery did not resume the original registration")
		}
	})
}
