package relayset

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestVerifiedReserveCannotInterruptLocalRetry(t *testing.T) {
	const (
		ip           = "https://1.1.1.1"
		otherIP      = "https://8.8.8.8"
		firstFailure = 10 * time.Millisecond
		spareAt      = 200 * time.Millisecond
		readyAt      = 300 * time.Millisecond
	)
	for _, reserve := range []bool{false, true} {
		t.Run(fmt.Sprintf("reserve=%t", reserve), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				input := relayplan.Input{Now: start}
				urls := []string{"https://a.example", "https://b.example", ip, otherIP}
				if reserve {
					urls = append(urls, "https://c.example", "https://d.example")
				}
				for _, url := range urls {
					input.Community = append(input.Community, relayplan.Candidate{URL: url, Source: relayplan.Community, Verified: true})
				}
				plan, err := relayplan.Build(input)
				if err != nil {
					t.Fatal(err)
				}
				var calls, spares atomic.Int32
				a := NewNetworkAdmissions(plan, nil, nil)
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(ctx context.Context, url string) (SenderConnection, error) {
					switch url {
					case urls[0], urls[1]:
						if time.Now().Equal(start) {
							return transientStartupFailure()
						}
						<-ctx.Done()
					case ip:
						if calls.Add(1) == 1 {
							time.Sleep(firstFailure)
							return transientStartupFailure()
						}
						if elapsed := time.Since(start); elapsed != firstFailure+senderRelayRetryInitial {
							t.Errorf("IP retry started at %v", elapsed)
						}
						if err := waitDialDelay(ctx, readyAt-time.Since(start)); err != nil {
							t.Errorf("IP retry interrupted at %v: %v", time.Since(start), err)
							return SenderConnection{}, err
						}
						return blockingTestConnection(), nil
					case otherIP:
						time.Sleep(spareAt)
					default:
						spares.Add(1)
						if time.Since(start) != spareAt {
							t.Errorf("spare started at %v", time.Since(start))
						}
						<-ctx.Done()
					}
					return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: relayv2.ErrProtocol}
				}, nil)
				time.Sleep(readyAt)
				synctest.Wait()
				var wantSpares int32
				if reserve {
					wantSpares = 1
				}
				if set.ReadyRelayURL() != ip || calls.Load() != 2 || spares.Load() != wantSpares {
					t.Fatalf("winner=%q IP calls=%d spare dials=%d", set.ReadyRelayURL(), calls.Load(), spares.Load())
				}
			})
		})
	}
}

func transientStartupFailure() (SenderConnection, error) {
	return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: errors.New("temporary transport failure")}
}

func TestLastCommunityRouteWaitsOnlyForBoundedWork(t *testing.T) {
	const peerA = "https://a.example"
	for _, wait := range []string{"quota", "shared check", "check backoff"} {
		t.Run(wait, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checked := make(chan struct{})
				const delay = time.Second
				start := time.Now()
				var reservations, dials, released atomic.Int32
				set, err := NewSender(t.Context(), []string{peerA}, func(context.Context, string) (SenderEndpoint, error) {
					cfg := newSenderRelayTestConfig(t, nil, &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
						dials.Add(1)
						return blockingTestConnection(), nil
					}}, nil)
					cfg.ReserveSource = func() SourceReservation {
						if reservations.Add(1) > 1 {
							return SourceReservation{Release: func() { released.Add(1) }}
						}
						switch wait {
						case "shared check":
							return SourceReservation{CheckDone: checked}
						case "check backoff":
							return SourceReservation{Failure: errors.New("check unavailable"), RetryAfter: delay}
						default:
							return SourceReservation{Changed: checked}
						}
					}
					return NewSenderLifecycle(cfg)
				})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { set.StopRecovery(); set.workers.Wait() }()
				synctest.Wait()
				if dials.Load() != 0 || reservations.Load() != 1 {
					t.Fatal("source wait spent a handshake or polled")
				}
				if wait == "quota" {
					ctx, cancel := context.WithTimeout(t.Context(), delay)
					defer cancel()
					if err := set.WaitReady(ctx); !errors.Is(err, errSourceCapacity) || !time.Now().Equal(start) {
						t.Fatalf("quota-only startup took %v: %v", time.Since(start), err)
					}
					return
				}
				time.Sleep(delay)
				close(checked)
				synctest.Wait()
				if set.ReadyRelayURL() != peerA || dials.Load() != 1 || reservations.Load() != 2 || released.Load() != 0 {
					t.Fatalf("winner=%q dials=%d reservations=%d released=%d", set.ReadyRelayURL(), dials.Load(), reservations.Load(), released.Load())
				}
			})
		})
	}
}
