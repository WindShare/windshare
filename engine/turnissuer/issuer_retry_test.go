package turnissuer

import (
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/turnsession"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestIssuerFailureIsLocalToSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := managedTestResolver(t, func(*http.Request) (*http.Response, error) {
			n := calls.Add(1)
			if n == 1 {
				return issuerReply(http.StatusServiceUnavailable, ""), nil
			}
			return temporaryCredential(n), nil
		})
		a, b := turnsession.NewSender(turngrant.Trace{}, r, time.Now), turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer a.Close()
		defer b.Close()
		if first := <-requestGrants(t, a, 1); first.Recheck.FallbackMS != 2_000 || first.Status != p.TURNOK {
			t.Fatal("missing sender retry deadline")
		}
		second := <-requestGrants(t, b, 1)
		if len(second.Grants) != 1 {
			t.Fatal("a transient failure delayed a separate receiver")
		}
		if blocked := <-requestGrants(t, a, 2); blocked.Recheck.FallbackMS != 2_000 || calls.Load() != 2 {
			t.Fatal("another session's success reopened the failed issuer")
		}
		time.Sleep(2 * time.Second)
		resumed := <-requestGrants(t, a, 3)
		if len(resumed.Grants) != 1 || resumed.Grants[0].Username == second.Grants[0].Username || calls.Load() != 3 {
			t.Fatal("retry did not obtain an independent credential")
		}
	})
}

func TestSlowSiblingCannotSwallowIssuerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		slow := relayprofile.Candidate{PublicURL: "https://slow.example", AccessKey: "fixture", ManagedTurn: true}
		fast := relayprofile.Candidate{PublicURL: "https://fast.example", AccessKey: "fixture", ManagedTurn: true}
		client := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "slow.example" {
				time.Sleep(3 * time.Second)
				return temporaryCredential(1), nil
			}
			if calls.Add(1) == 1 {
				return issuerReply(http.StatusServiceUnavailable, ""), nil
			}
			return temporaryCredential(2), nil
		})}
		resolver := testResolver(t, nil, []relayprofile.Registration{slow.Registration(), fast.Registration()}, []relayprofile.Candidate{slow, fast}, Options{HTTP: client})
		s := turnsession.NewSender(turngrant.Trace{}, resolver, time.Now)
		defer s.Close()
		first := <-requestGrants(t, s, 1)
		if len(first.Grants) != 1 || first.Status != p.TURNOK || first.Recheck.FallbackMS != 1 {
			t.Fatal("missed elapsed deadline or charged a failure to the batch")
		}
		time.Sleep(time.Millisecond)
		second := <-requestGrants(t, s, 2)
		if len(second.Grants) != 2 || second.Grants[0].GrantID != first.Grants[0].GrantID || calls.Load() != 2 {
			t.Fatal("recovery replaced a retained grant or lost the missing service")
		}
	})
}

func TestDiscoveryFailureRespectsIssuerBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var probes atomic.Int32
		candidate := relayprofile.Candidate{PublicURL: "https://pending.example", AccessKey: "fixture"}
		client := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost {
				return temporaryCredential(1), nil
			}
			if probes.Add(1) < 3 {
				return issuerReply(http.StatusServiceUnavailable, ""), nil
			}
			return issuerReply(http.StatusOK, `{"managed_turn":true}`), nil
		})}
		r := testResolver(t, nil, []relayprofile.Registration{candidate.Registration()}, []relayprofile.Candidate{candidate}, Options{HTTP: client})
		r.probes.Wait()
		s := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer s.Close()
		for id := uint64(1); id <= 2; id++ {
			if got := <-requestGrants(t, s, id); got.Recheck.FallbackMS != 2_000 || probes.Load() != 2 {
				t.Fatal("repeated discovery during backoff")
			}
		}
		time.Sleep(2 * time.Second)
		if got := <-requestGrants(t, s, 3); len(got.Grants) != 1 || probes.Load() != 3 {
			t.Fatal("discovery did not resume")
		}
	})
}
