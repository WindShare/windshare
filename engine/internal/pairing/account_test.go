package pairing

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/engine/internal/share"
	"github.com/windshare/windshare/engine/relayprofile"
)

type pickupLogin struct {
	done   chan struct{}
	ticket func(string) (string, error)
}

func (l *pickupLogin) Done() <-chan struct{} { return l.done }
func (l *pickupLogin) Ticket(_ context.Context, rejected string) (string, error) {
	return l.ticket(rejected)
}

func TestPinnedRepeatRequiresLiveLoginBeforeReplacingSingle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		single, account, renewed := newPipe(), newPipe(), newPipe()
		for _, p := range []*pipe{single, account, renewed} {
			p.automatic(45)
		}
		pool, source := testPool(t, single, account, renewed)
		source.Relays = relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: "https://private.example", AccessKey: "private"}})
		var selected TicketSource
		lookups := 0
		pool.CurrentAccount = func() TicketSource { lookups++; return selected }
		connect := pool.connect
		var tokens []string
		pool.connect = func(ctx context.Context, s Service) (socket, error) {
			if s.BaseURL() != pool.Directory.network.Service {
				t.Error("misdirected pickup authorization")
			}
			tokens = append(tokens, s.bearer)
			return connect(ctx, s)
		}
		owner := publish(t)
		id, err := pool.Open(t.Context(), owner, source, share.SinglePickup)
		if err != nil || lookups != 0 {
			t.Fatal("single pickup requested account", err)
		}
		code, err := owner.PairingCode(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Open(t.Context(), owner, source, share.ReusablePickup); !errors.Is(err, ErrLoginRequired) {
			t.Fatal(err)
		}
		if current, err := owner.PairingCode(id); err != nil || current != code || single.closed.Load() {
			t.Fatal("cancelled sign-in displaced one-time offer", err)
		}
		var rotated atomic.Bool
		login := &pickupLogin{done: make(chan struct{}), ticket: func(string) (string, error) {
			if rotated.Load() {
				return "renewed", nil
			}
			return "initial", nil
		}}
		selected = login
		id, err = pool.Open(t.Context(), owner, source, share.ReusablePickup)
		if err != nil {
			t.Fatal(err)
		}
		before, err := owner.PairingCode(id)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		rotated.Store(true)
		time.Sleep(31 * time.Second)
		synctest.Wait()
		writes := renewed.recorded()
		if len(writes) != 1 || writes[0][1] != resumeOp || !bytes.Equal(writes[0][requestHeader:requestHeader+leaseBytes], account.recorded()[1][requestHeader:]) {
			t.Fatal("renewal did not resume original lease")
		}
		if current, err := owner.PairingCode(id); err != nil || current != before || !account.closed.Load() {
			t.Fatal("refresh lost or changed code", err)
		}
		if len(tokens) != 3 || tokens[0] != "" || tokens[1] != "initial" || tokens[2] != "renewed" {
			t.Fatal("connections crossed identities")
		}
		close(login.done)
		synctest.Wait()
		if owner.PairingStatus().Phase != share.PairingLost || !renewed.closed.Load() {
			t.Fatal("logout left the offer active")
		}
		if _, err := owner.Ready(t.Context()); err != nil {
			t.Fatal("login loss interrupted ordinary sharing", err)
		}
	})
}

func TestLogoutDuringUpgradeCannotPublishAReusableCode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPipe()
		p.automatic(45)
		pool, source := testPool(t, p)
		login := &pickupLogin{done: make(chan struct{}), ticket: func(string) (string, error) { return "old", nil }}
		pool.CurrentAccount = func() TicketSource { return login }
		pool.connect = func(context.Context, Service) (socket, error) {
			close(login.done)
			return p, nil
		}
		owner := publish(t)
		if _, err := pool.Open(t.Context(), owner, source, share.ReusablePickup); !errors.Is(err, ErrDenied) {
			t.Fatal(err)
		}
		if len(p.recorded()) != 0 || !p.closed.Load() || owner.PairingStatus().Problem != share.PairingDenied {
			t.Fatal("late upgrade retained a logged-out session")
		}
	})
}

func TestDiscoveredRepeatNeverConsultsOfficialAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPipe()
		p.automatic(45)
		pool, _ := testPool(t, p)
		pool.CurrentAccount = func() TicketSource { t.Fatal("discovery inherited official login"); return nil }
		if _, err := pool.Open(t.Context(), publish(t), selfHosted(pool), share.ReusablePickup); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOfficialGenerationChallengeReissuesAtMostOnce(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authorization := r.Header.Get("Authorization")
			attempt := requests.Add(1)
			if attempt == 1 && authorization != "Bearer old.cert" || attempt == 2 && authorization != "Bearer new.cert" {
				t.Error("unexpected presentation")
			}
			if mismatch {
				w.Header().Set("X-Windshare-Error", "generation_mismatch")
			}
			w.WriteHeader(http.StatusConflict)
		}))
		target, err := Anonymous(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		login := &pickupLogin{done: make(chan struct{}), ticket: func(rejected string) (string, error) {
			if rejected == "" {
				return "old.cert", nil
			}
			if rejected != "old.cert" {
				t.Error("rejection did not identify the stale ticket")
			}
			return "new.cert", nil
		}}
		pool := &Pool{}
		s := sender{pool: pool, target: target, tickets: login}
		_, err = s.acquire(t.Context())
		server.Close()
		if mismatch && (!errors.Is(err, ErrDenied) || requests.Load() != 2) || !mismatch && (!errors.Is(err, ErrUnavailable) || requests.Load() != 1) {
			t.Fatal("unexpected refresh policy", mismatch, err, requests.Load())
		}
	}
}
