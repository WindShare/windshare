package turnissuer

import (
	"context"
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

func requestGrants(t *testing.T, sender *turnsession.Sender, id uint64, services ...string) <-chan p.TURNGrants {
	t.Helper()
	body, err := p.EncodeTURNDemand(p.TURNDemand{RequestID: id, Mode: p.TURNAll, ServiceIDs: services})
	if err != nil {
		t.Fatal(err)
	}
	replies := make(chan p.TURNGrants, 1)
	if err := sender.Handle(t.Context(), body, func(_ context.Context, reply []byte) error {
		grants, err := p.DecodeTURNGrants(reply)
		if err != nil {
			t.Error(err)
		}
		replies <- grants
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return replies
}

func TestManagedRecoveryReauthorizesWithoutSpendingAnotherCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		renewing, release := make(chan struct{}), make(chan struct{})
		client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			switch attempts.Add(1) {
			case 2:
				close(renewing)
				<-release
			case 3:
				return issuerReply(http.StatusTooManyRequests, ""), nil
			}
			return issuerReply(http.StatusOK, `{"urls":["turn:local"],"username":"u","password":"p","ttl_seconds":60}`), nil
		})}
		relay := relayprofile.Candidate{PublicURL: "https://private.example", AccessKey: "fixture", ManagedTurn: true}
		resolver := testResolver(t, nil, []relayprofile.Registration{relay.Registration()}, []relayprofile.Candidate{relay}, Options{HTTP: client})
		sender := turnsession.NewSender(turngrant.Trace{}, resolver, time.Now)
		defer sender.Close()
		start := time.Now()
		original := (<-requestGrants(t, sender, 1)).Grants[0]
		time.Sleep(40 * time.Second)
		recovery := (<-requestGrants(t, sender, 2, original.ServiceID)).Grants[0]
		previous, ok := sender.Lookup(original.GrantID)
		if !ok || previous.ValidForMS != 20_000 || recovery.ValidForMS != previous.ValidForMS || recovery.RenewAfterMS != 5_000 ||
			recovery.GrantID == original.GrantID || attempts.Load() != 1 {
			t.Fatal("recovery must rotate only the grant and preserve the credential deadline")
		}

		// A recovery cannot move the original 15-second renewal margin.
		time.Sleep(time.Until(start.Add(45 * time.Second)))
		targeted := requestGrants(t, sender, 3, original.ServiceID)
		<-renewing
		full := requestGrants(t, sender, 4)
		synctest.Wait()
		other := turnsession.NewSender(turngrant.Trace{}, resolver, time.Now)
		defer other.Close()
		denied := <-requestGrants(t, other, 1)
		close(release)
		a, b := <-targeted, <-full
		if attempts.Load() != 3 || denied.Status != p.TURNOK || denied.Recheck.FallbackMS != 2_000 || len(denied.Grants) != 0 {
			t.Fatal("overlapping requests must share one issuance only within the same session")
		}
		if len(a.Grants) != 1 || len(b.Grants) != 1 || a.Grants[0].GrantID != b.Grants[0].GrantID ||
			a.Grants[0].GrantID == recovery.GrantID || a.Grants[0].ValidForMS != 60_000 {
			t.Fatal("concurrent renewal did not publish exactly one fresh grant")
		}
		// A 429 without a deadline uses this session's transient retry budget.
		if got := <-requestGrants(t, other, 2); got.Recheck.FallbackMS != 2_000 || attempts.Load() != 3 {
			t.Fatal("duplicate full demand bypassed issuer backoff")
		}
		time.Sleep(2 * time.Second)
		if got := <-requestGrants(t, other, 3); got.Status != p.TURNOK || len(got.Grants) != 1 || attempts.Load() != 4 {
			t.Fatal("a rejected attempt poisoned recovery")
		}
	})
}
