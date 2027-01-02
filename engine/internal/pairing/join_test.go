package pairing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
)

func TestJoinUpgradeIsAnonymousAndNeverFollowsRedirects(t *testing.T) {
	var requests atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/mounted/join" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("receiver used a credential or followed a redirect")
		}
		http.Redirect(w, r, "/sender", http.StatusTemporaryRedirect)
	}))
	defer service.Close()
	endpoint, err := networkendpoint.NormalizePairing(service.URL + "/mounted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dialJoin(t.Context(), endpoint); !errors.Is(err, ErrUnavailable) || requests.Load() != 1 {
		t.Fatal("redirect was not rejected", err)
	}
}

type oversizedJoin struct{ *pipe }

func (oversizedJoin) Read(context.Context) (websocket.MessageType, []byte, error) {
	return 0, nil, websocket.ErrMessageTooBig
}

func TestPickupDoesNotRecoverInvalidFramesOrRefusals(t *testing.T) {
	for _, tc := range []struct {
		event []byte
		want  error
	}{
		{[]byte{1, refusalEvent, byte(wire.Busy)}, ErrBusy},
		{[]byte{1, refusalEvent, byte(wire.RateLimited)}, ErrBusy},
		{[]byte{1, refusalEvent, byte(wire.Unavailable)}, ErrRefused},
		{[]byte{1, deliveryEvent}, wire.ErrFrame},
		{append([]byte{1, recoveryEvent}, make([]byte, 32)...), wire.ErrFrame},
		{nil, wire.ErrFrame},
	} {
		conn := newPipe()
		p := pickup{conn: conn}
		if tc.event == nil {
			p.conn = oversizedJoin{conn}
		} else {
			conn.incoming <- tc.event
		}
		if _, err := p.delivery(t.Context(), &submitted{}); !errors.Is(err, tc.want) {
			t.Errorf("delivery error = %v, want %v", err, tc.want)
		}
	}
}

func TestRejoinRespectsSourceRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slot, err := pairing.ParseSlot("007")
		if err != nil {
			t.Fatal(err)
		}
		binding, err := pairing.NewContext("https://example.com/pairing", slot)
		if err != nil {
			t.Fatal(err)
		}
		p := pickup{binding: binding}
		defer p.disconnect()
		var dials int
		p.connect = func(context.Context, networkendpoint.Pairing) (socket, error) {
			dials++
			conn := newPipe()
			conn.incoming <- []byte{1, refusalEvent, byte(wire.RateLimited)}
			return conn, nil
		}
		if _, err := p.delivery(t.Context(), &submitted{id: wire.AttemptID{1}}); !errors.Is(err, ErrBusy) || dials != 1 {
			t.Fatal("continued after source rate limit", err, dials)
		}
	})
}
