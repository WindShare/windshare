package turnissuer

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/turnsession"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func managedTestResolver(t *testing.T, transport transportFunc, manual ...relayconfig.TURNService) *Resolver {
	t.Helper()
	relay := relayprofile.Candidate{PublicURL: "https://private.example", AccessKey: "fixture", ManagedTurn: true}
	return testResolver(t, manual, []relayprofile.Registration{relay.Registration()}, []relayprofile.Candidate{relay}, Options{HTTP: &http.Client{Transport: transport}})
}

func temporaryCredential(n int32) *http.Response {
	return issuerReply(http.StatusOK, fmt.Sprintf(`{"urls":["turn:local"],"username":"session-%d","password":"fixture","ttl_seconds":1800}`, n))
}

func TestManagedQuotaRecheckCoalescesDenialsAndRecoversAfterLimitIncrease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		r := managedTestResolver(t, func(*http.Request) (*http.Response, error) {
			n := calls.Add(1)
			if n == 2 {
				<-release
			}
			if n <= 2 {
				return issuerReply(http.StatusTooManyRequests, `{"retry_after_ms":60000}`), nil
			}
			return temporaryCredential(n), nil
		})
		a, b := turnsession.NewSender(turngrant.Trace{}, r, time.Now), turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer a.Close()
		defer b.Close()
		if got := <-requestGrants(t, a, 1); got.Recheck.FallbackMS != 60_000 {
			t.Fatal("lost managed quota deadline")
		}
		time.Sleep(time.Minute)
		left := requestGrants(t, a, 2)
		synctest.Wait()
		right := requestGrants(t, b, 1)
		synctest.Wait()
		close(release)
		for _, result := range []p.TURNGrants{<-left, <-right} {
			if result.Recheck.FallbackMS != 60_000 || len(result.Grants) != 0 || calls.Load() != 2 {
				t.Fatal("concurrent receivers did not share the refusal")
			}
		}
		time.Sleep(time.Minute)
		left, right = requestGrants(t, a, 3), requestGrants(t, b, 2)
		first, second := <-left, <-right
		if len(first.Grants) != 1 || len(second.Grants) != 1 || first.Grants[0].Username == second.Grants[0].Username || calls.Load() != 4 {
			t.Fatal("policy change failed to restore separate session credentials on the same share")
		}
	})
}

func TestManagedCooldownKeepsParallelRecheckIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parallel := relayconfig.TURNService{ID: "parallel", Role: relayconfig.RoleParallel, Kind: relayconfig.TURNCloudflare, KeyID: "key", APIToken: "fixture"}
		r := managedTestResolver(t, func(req *http.Request) (*http.Response, error) {
			delay := "60"
			if req.URL.Host == "rtc.live.cloudflare.com" {
				delay = "120"
			}
			resp := issuerReply(http.StatusTooManyRequests, "")
			resp.Header.Set("Retry-After", delay)
			return resp, nil
		}, parallel)
		s := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer s.Close()
		both := <-requestGrants(t, s, 1)
		if both.Recheck != (p.TURNRecheck{ParallelMS: 120_000, FallbackMS: 60_000}) {
			t.Fatalf("merged independent clocks: %+v", both.Recheck)
		}
		time.Sleep(30 * time.Second)
		only := r.Issue(t.Context(), turngrant.IssueRequest{Mode: p.TURNParallel})
		if !only.Recheck.Fallback.IsZero() || time.Until(only.Recheck.Parallel) != 90*time.Second {
			t.Fatal("parallel request included a fallback window")
		}
	})
}

func TestManagedRepeatedNegotiationFailureReplacesOnlyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := managedTestResolver(t, func(*http.Request) (*http.Response, error) { return temporaryCredential(calls.Add(1)), nil })
		s := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer s.Close()
		original := (<-requestGrants(t, s, 1)).Grants[0]
		bound, ok := s.BindOffer(original.GrantID)
		if !ok {
			t.Fatal("missing offer")
		}
		retry := func(id uint64, previous p.TURNGrant, want int32) p.TURNGrant {
			t.Helper()
			s.RecordNegotiation(previous.GrantID, false)
			s.RecordNegotiation(previous.GrantID, false)
			time.Sleep(2 * time.Second)
			reply := <-requestGrants(t, s, id, previous.ServiceID)
			if len(reply.Grants) != 1 || calls.Load() != want || reply.Grants[0].GrantID == previous.GrantID {
				t.Fatalf("request %d: grants=%d calls=%d", id, len(reply.Grants), calls.Load())
			}
			return reply.Grants[0]
		}
		second := retry(2, original, 1)
		s.RecordNegotiation(second.GrantID, true)
		third := retry(3, second, 1)
		s.RecordNegotiation(original.GrantID, false)
		replacement := retry(4, third, 2)
		if replacement.Username == original.Username {
			t.Fatal("rotation reused the suspect password")
		}
		fifth := retry(5, replacement, 2)
		retry(6, fifth, 2)
		if _, ok := bound.GrantAt(time.Now()); !ok {
			t.Fatal("early replacement revoked an already accepted offer")
		}
		time.Sleep(1770 * time.Second)
		if len((<-requestGrants(t, s, 7, original.ServiceID)).Grants) != 1 || calls.Load() != 3 {
			t.Fatal("rotation blocked scheduled renewal")
		}
	})
}

func TestEarlyReplacementFailureDoesNotRepeatBeforeRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := managedTestResolver(t, func(*http.Request) (*http.Response, error) {
			n := calls.Add(1)
			if n == 2 {
				return issuerReply(http.StatusServiceUnavailable, ""), nil
			}
			return temporaryCredential(n), nil
		})
		s := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer s.Close()
		first := (<-requestGrants(t, s, 1)).Grants[0]
		s.RecordNegotiation(first.GrantID, false)
		time.Sleep(2 * time.Second)
		second := (<-requestGrants(t, s, 2, first.ServiceID)).Grants[0]
		s.RecordNegotiation(second.GrantID, false)
		time.Sleep(10 * time.Second)
		failed := <-requestGrants(t, s, 3, first.ServiceID)
		if failed.Status != p.TURNRetryLater || calls.Load() != 2 {
			t.Fatal("missing single early attempt")
		}
		time.Sleep(30 * time.Second)
		rebound := <-requestGrants(t, s, 4, first.ServiceID)
		if len(rebound.Grants) != 1 || calls.Load() != 2 || rebound.Grants[0].RenewAfterMS != first.RenewAfterMS-42_000 {
			t.Fatal("transient error repeated an early issuance or changed renewal")
		}
	})
}

func TestEarlyReplacementSurvivesQuotaDenial(t *testing.T) {
	for _, body := range []string{`{"retry_after_ms":6000}`, ""} {
		t.Run("429"+body, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				r := managedTestResolver(t, func(*http.Request) (*http.Response, error) {
					n := calls.Add(1)
					if n == 2 {
						return issuerReply(http.StatusTooManyRequests, body), nil
					}
					return temporaryCredential(n), nil
				})
				s := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
				defer s.Close()
				first := (<-requestGrants(t, s, 1)).Grants[0]
				s.RecordNegotiation(first.GrantID, false)
				time.Sleep(2 * time.Second)
				second := (<-requestGrants(t, s, 2, first.ServiceID)).Grants[0]
				s.RecordNegotiation(second.GrantID, false)
				time.Sleep(10 * time.Second)
				denied := <-requestGrants(t, s, 3, first.ServiceID)
				if len(denied.Grants) != 0 || calls.Load() != 2 {
					t.Fatal("expected exactly one denied rotation")
				}
				if body != "" {
					if denied.Recheck.FallbackMS != 6000 {
						t.Fatal("lost rotation deadline")
					}
					time.Sleep(3 * time.Second)
					early := <-requestGrants(t, s, 4, first.ServiceID)
					if len(early.Grants) != 0 || early.Recheck.FallbackMS != 3000 || calls.Load() != 2 {
						t.Fatal("rebound suspect credential in cooldown")
					}
				}
				time.Sleep(3 * time.Second)
				recovered := <-requestGrants(t, s, 5, first.ServiceID)
				if len(recovered.Grants) != 1 || calls.Load() != 3 || recovered.Grants[0].Username == first.Username {
					t.Fatal("explicit refusal suppressed early rotation")
				}
				g := recovered.Grants[0]
				if first.Role != p.TURNRoleFallback || second.Role != first.Role || g.Role != first.Role {
					t.Fatal("lost managed fallback role during rebind or rotation")
				}
				for _, id := range []uint64{6, 7} {
					s.RecordNegotiation(g.GrantID, false)
					time.Sleep(2 * time.Second)
					g = (<-requestGrants(t, s, id, g.ServiceID)).Grants[0]
				}
				if calls.Load() != 3 {
					t.Fatal("rotation bypassed the renewal-window guard")
				}
			})
		})
	}
}
