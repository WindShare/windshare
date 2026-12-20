package turnissuer

import (
	"net/http"
	"slices"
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

func TestTURNRetryDeadline(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		header, body string
		want         time.Time
	}{
		{"2", `{"retry_after_ms":1501}`, now.Add(1501 * time.Millisecond)},
		{"120", "", now.Add(2 * time.Minute)},
		{now.Add(time.Minute).Format(http.TimeFormat), "", now.Add(time.Minute)},
		{"18446744073709551615", "", now.Add(24 * time.Hour)},
		{"0", `{"retry_after_ms":-1}`, time.Time{}},
		{"bad", "", time.Time{}},
	} {
		if got := retryDeadline(now, tc.header, []byte(tc.body)); !got.Equal(tc.want) {
			t.Errorf("header %q body %q: %s, want %s", tc.header, tc.body, got, tc.want)
		}
	}
}

func TestManagedQuotaBackfillsFourthPathAndPreservesSessionCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 2 {
				refusal := issuerReply(http.StatusTooManyRequests, "")
				refusal.Header.Set("Retry-After", "120")
				return refusal, nil
			}
			return issuerReply(http.StatusOK, `{"urls":["turn:local"],"username":"u","password":"p","ttl_seconds":1800}`), nil
		})}
		relay := relayprofile.Candidate{PublicURL: "https://private.example", AccessKey: "fixture", ManagedTurn: true}
		manual := []relayconfig.TURNService{staticService("a"), staticService("b"), staticService("c"), staticService("d")}
		r := testResolver(t, manual, []relayprofile.Registration{relay.Registration()}, []relayprofile.Candidate{relay}, Options{HTTP: client})
		live := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer live.Close()
		other := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer other.Close()
		id := r.sources[4].ID
		has := func(g p.TURNGrants, id string) bool {
			return slices.ContainsFunc(g.Grants, func(v p.TURNGrant) bool { return v.ServiceID == id })
		}
		first := <-requestGrants(t, live, 1)
		if !has(first, id) {
			t.Fatal("missing initial fallback")
		}
		denied := <-requestGrants(t, other, 1)
		if denied.Status != p.TURNOK || denied.Recheck.FallbackMS != 120_000 || len(denied.Grants) != 4 || !has(denied, "d") || has(denied, id) {
			t.Fatal("limited issuer displaced a usable parallel path")
		}
		time.Sleep(119 * time.Second)
		reuse := <-requestGrants(t, live, 2, id)
		if !has(reuse, id) || reuse.Recheck.FallbackMS != 0 {
			t.Fatal("a different session's quota blocked a reusable credential")
		}
		waiting := <-requestGrants(t, other, 2)
		if waiting.Recheck.FallbackMS != 1000 || len(waiting.Grants) != 4 || calls.Load() != 2 {
			t.Fatal("issued during cooldown or lost its deadline")
		}
		time.Sleep(time.Second)
		recovered := <-requestGrants(t, other, 3)
		if !has(recovered, id) || recovered.Recheck.FallbackMS != 0 || calls.Load() != 3 {
			t.Fatal("issuer did not return after reset")
		}
	})
}

func TestManagedOnlyQuotaReopensAtTheServerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			switch calls.Add(1) {
			case 1:
				return issuerReply(http.StatusTooManyRequests, `{"retry_after_ms":120000}`), nil
			case 3:
				return issuerReply(http.StatusTooManyRequests, `{"retry_after_ms":500}`), nil
			}
			return issuerReply(http.StatusOK, `{"urls":["turn:local"],"username":"u","password":"p","ttl_seconds":60}`), nil
		})}
		relay := relayprofile.Candidate{PublicURL: "https://private.example", AccessKey: "fixture", ManagedTurn: true}
		r := testResolver(t, nil, []relayprofile.Registration{relay.Registration()}, []relayprofile.Candidate{relay}, Options{HTTP: client})
		s := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer s.Close()
		initial := <-requestGrants(t, s, 1)
		if initial.Status != p.TURNOK || initial.Recheck.FallbackMS != 120_000 || len(initial.Grants) != 0 {
			t.Fatal("temporarily empty deployment disabled or consumed transient retries")
		}
		time.Sleep(2 * time.Minute)
		fresh := <-requestGrants(t, s, 2)
		if len(fresh.Grants) != 1 || fresh.Recheck.FallbackMS != 0 {
			t.Fatal("issuer still blocked after midnight or hour reset")
		}
		id := fresh.Grants[0].ServiceID
		time.Sleep(45 * time.Second)
		denied := <-requestGrants(t, s, 3, id)
		if denied.Recheck.FallbackMS != 500 || len(denied.Grants) != 0 {
			t.Fatal("lost the precise remaining window")
		}
		time.Sleep(500 * time.Millisecond)
		renewed := <-requestGrants(t, s, 4, id)
		if len(renewed.Grants) != 1 || calls.Load() != 4 {
			t.Fatal("local refresh guard delayed a quota retry")
		}
	})
}

func TestManagedRenewalAfterLateRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return issuerReply(http.StatusOK, `{"urls":["turn:local"],"username":"u","password":"p","ttl_seconds":1800}`), nil
		})}
		relay := relayprofile.Candidate{PublicURL: "https://private.example", AccessKey: "fixture", ManagedTurn: true}
		r := testResolver(t, nil, []relayprofile.Registration{relay.Registration()}, []relayprofile.Candidate{relay}, Options{HTTP: client})
		s := turnsession.NewSender(turngrant.Trace{}, r, time.Now)
		defer s.Close()
		id := (<-requestGrants(t, s, 1)).Grants[0].ServiceID
		time.Sleep(1769 * time.Second)
		rebound := (<-requestGrants(t, s, 2, id)).Grants[0]
		if rebound.ValidForMS != 31000 || rebound.RenewAfterMS != 1000 || calls.Load() != 1 {
			t.Fatal("recovery changed the credential's renewal window")
		}
		time.Sleep(time.Second)
		fresh := <-requestGrants(t, s, 3, id)
		if len(fresh.Grants) != 1 || fresh.Grants[0].RenewAfterMS != 1_770_000 || calls.Load() != 2 {
			t.Fatal("recovery throttled timely renewal")
		}
	})
}
