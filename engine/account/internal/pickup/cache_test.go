package pickup

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

func TestCacheBindsPurposeDeviceGenerationAndLifetime(t *testing.T) {
	data, err := os.ReadFile("../../../../testdata/network/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Now     int64
		Root    string
		Next    string `json:"next_certificate"`
		Pairing Response
		Session struct {
			Account, Credential [16]byte
			Ticket              string
		}
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	root, err := serviceauthority.PublicKey(vector.Root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(vector.Now, 0)
	account, id := vector.Session.Account, vector.Session.Credential
	fresh := func() Cache { return New(root, account, id) }
	cache := fresh()
	bearer, err := cache.Install(now, "", vector.Pairing)
	if err != nil || cache.Generation() == 0 || cache.Current(now, vector.Pairing.Certificate) != bearer {
		t.Fatal("valid ticket rejected", err)
	}
	cache.Reject("stale")
	expires := now.Add(serviceauthority.TicketLifetime * time.Second)
	if cache.Current(expires.Add(-time.Second), "") != bearer || cache.Current(expires, "") != "" || cache.Current(now, vector.Next) != "" {
		t.Fatal("expiry, rejection or generation barrier violated")
	}
	cache.Reject(bearer)
	if cache.Current(now, "") != "" || cache.Generation() == 0 {
		t.Fatal("rejection must preserve generation only")
	}
	if _, err := cache.Install(now, vector.Next, vector.Pairing); !errors.Is(err, serviceauthority.ErrRollback) {
		t.Fatal("stale certificate accepted", err)
	}
	for _, test := range []struct {
		cache    Cache
		response Response
	}{
		{New(root, account, [16]byte{}), vector.Pairing},
		{New(root, [16]byte{}, id), vector.Pairing},
		{New([32]byte{}, account, id), vector.Pairing},
		{fresh(), Response{Ticket: vector.Session.Ticket, Certificate: vector.Pairing.Certificate}},
	} {
		if value, err := test.cache.Install(now, "", test.response); err == nil || value != "" || test.cache.Generation() != 0 {
			t.Fatal("untrusted claims entered cache")
		}
	}
}
