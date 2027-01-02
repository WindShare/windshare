package account

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account/internal/pickup"
)

func pickupFixture(t *testing.T) (Config, pickup.Response) {
	t.Helper()
	cfg, issued := accountFixture(t)
	cfg.Store = &MemoryStore{record: cachedRecord(issued)}
	data, err := os.ReadFile("../../testdata/network/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct{ Pairing pickup.Response }
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	return cfg, vectors.Pairing
}

func TestPickupUsesDedicatedDeviceTicketWithoutChangingRelayAuthorization(t *testing.T) {
	cfg, issued := pickupFixture(t)
	before, _ := cfg.Store.Load(t.Context())
	var calls atomic.Int32
	cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != pairingTicketPath || r.Header.Get("Authorization") != "Bearer "+before.Credential.Secret {
			t.Error("unexpected ticket route or credential")
		}
		calls.Add(1)
		return accountReply(t, http.StatusOK, issued), nil
	})
	service := testService(t, cfg)
	p := service.Pickup()
	if p == nil || p != service.Pickup() || calls.Load() != 0 {
		t.Fatal("preflight performed work")
	}
	results := make(chan string, 4)
	for range cap(results) {
		go func() {
			bearer, err := p.Ticket(t.Context(), "")
			if err != nil {
				t.Error(err)
			}
			results <- bearer
		}()
	}
	for range cap(results) {
		if <-results != issued.Ticket+"."+issued.Certificate {
			t.Fatal("wrong presentation")
		}
	}
	after, _ := cfg.Store.Load(t.Context())
	if !reflect.DeepEqual(before, after) || service.refreshDemand().active() || calls.Load() != 1 {
		t.Fatal("pickup changed stored login, relay demand, or duplicated issuance")
	}
	if strings.Contains(fmt.Sprintf("%#v", p), issued.Ticket) {
		t.Fatal("printable pickup bearer")
	}
	if _, err := p.Ticket(t.Context(), issued.Ticket+"."+issued.Certificate); err != nil || calls.Load() != 2 {
		t.Fatal("generation refusal did not force issuance", err)
	}
}

func TestPickupRefusalStopsEveryOfferUsingThatDevice(t *testing.T) {
	cfg, issued := pickupFixture(t)
	calls := 0
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return accountReply(t, http.StatusOK, issued), nil
		}
		return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentialRevoked}), nil
	})
	service := testService(t, cfg)
	session := service.Pickup()
	bearer, err := session.Ticket(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Ticket(t.Context(), bearer); !errors.Is(err, ErrPickupDenied) {
		t.Fatal(err)
	}
	select {
	case <-session.Done():
	default:
		t.Fatal("rejected grant still active")
	}
	if _, err := session.Ticket(t.Context(), ""); !errors.Is(err, ErrPickupDenied) || calls != 2 {
		t.Fatal("retired session retried", err)
	}
}

func TestPickupRetiresOutstandingRequestOnLogout(t *testing.T) {
	cfg, issued := pickupFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		close(started)
		<-release
		return accountReply(t, 200, issued), nil
	})
	service := testService(t, cfg)
	previous := service.Pickup()
	done := make(chan error, 1)
	go func() { _, err := previous.Ticket(t.Context(), ""); done <- err }()
	<-started
	_, err := cfg.Store.Update(t.Context(), func(Record) (Record, error) { return Record{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ReloadSelection(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(release)
	if !errors.Is(<-done, ErrPickupDenied) || service.Pickup() != nil {
		t.Fatal("late ticket revived a login")
	}
	select {
	case <-previous.Done():
	default:
		t.Fatal("logout did not revoke live sessions")
	}
}

func TestPickupRenewsAcrossTwelveHoursOnlyOnDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, original := accountFixture(t)
		now := time.Now()
		root := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		key := ed25519.NewKeyFromSeed([]byte(strings.Repeat("k", ed25519.SeedSize)))
		cfg.Root = [32]byte(root.Public().(ed25519.PublicKey))
		cfg.Now = time.Now
		cfg.Store = &MemoryStore{record: Record{Credential: cachedRecord(original).Credential}}
		signed := func(k ed25519.PrivateKey, domain string, fields ...any) string {
			raw, err := cbor.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			sig := ed25519.Sign(k, append([]byte(domain), raw...))
			return base64.RawURLEncoding.EncodeToString(append(raw, sig...))
		}
		certificate := signed(root, serviceauthority.CertificateDomain, 1, cfg.Root[:], 1, []byte(key.Public().(ed25519.PublicKey)), now.Unix(), now.Add(48*time.Hour).Unix())
		var calls atomic.Int32
		cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 2 {
				return nil, context.DeadlineExceeded
			}
			issued := time.Now().Unix()
			ticket := signed(key, serviceauthority.PairingTicketDomain, 1, cfg.Root[:], 1, original.Account[:], original.Credential[:], issued, issued+serviceauthority.TicketLifetime, "pairing")
			return accountReply(t, 200, pickup.Response{Certificate: certificate, Ticket: ticket}), nil
		})
		service := testService(t, cfg)
		p := service.Pickup()
		first, err := p.Ticket(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(12*time.Hour - TicketMargin)
		if calls.Load() != 1 {
			t.Fatal("unrequested refresh")
		}
		if cached, err := p.Ticket(t.Context(), ""); err != nil || cached != first || calls.Load() != 2 {
			t.Fatal("transient outage dropped a valid ticket", err)
		}
		time.Sleep(PollInterval)
		next, err := p.Ticket(t.Context(), "")
		if err != nil || first == next || calls.Load() != 3 {
			t.Fatal("failed to rotate", err)
		}
		time.Sleep(2 * TicketMargin)
		if got, err := p.Ticket(t.Context(), first); err != nil || got != next || calls.Load() != 3 {
			t.Fatal("stale rejection dropped a newer grant", err)
		}
	})
}
