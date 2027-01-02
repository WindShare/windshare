package pairing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/engine/builtinnetwork"
	"github.com/windshare/windshare/engine/internal/share"
	"github.com/windshare/windshare/engine/relayprofile"
)

type discoveryTransport func(*http.Request) (*http.Response, error)

func (f discoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestReleasePickupIgnoresRelayCredentialsAndSkipsDiscovery(t *testing.T) {
	config, err := builtinnetwork.Config("")
	if err != nil {
		t.Fatal(err)
	}
	directory := NewDirectory(config)
	directory.transport = discoveryTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("official pickup attempted discovery")
		return nil, ErrUnavailable
	})
	for _, frontend := range []string{"https://ws.ourworld.top/", "https://windshare.cc"} {
		route, err := directory.Route(frontend)
		if err != nil {
			t.Fatal(err)
		}
		endpoint, err := directory.Resolve(t.Context(), route)
		if err != nil || endpoint.BaseURL != "https://api.ourworld.top/v1/pairing" {
			t.Fatal("unexpected official pairing endpoint", err)
		}
		source := Source{Frontend: frontend, Relays: relayprofile.UseExplicit([]relayprofile.Candidate{
			{PublicURL: "https://private.example", AccessKey: "private"},
		})}
		if source.bind(route, endpoint).bearer != "" {
			t.Fatal("official pairing inherited a relay credential")
		}
	}
}

func TestDiscoveredServiceRequiresExactLocalGrant(t *testing.T) {
	directory := Directory{}
	route, err := directory.Route("https://host.example/portal/")
	if err != nil {
		t.Fatal(err)
	}
	directory.transport = discoveryTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://host.example/.well-known/windshare" || req.Method != http.MethodGet ||
			req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("Referer") != "" {
			t.Error("discovery was not an anonymous origin lookup")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"relay_url":"https://elsewhere.example","pairing":{"/portal":"/team/v2/pairing"}}`))}, nil
	})
	endpoint, err := directory.Resolve(t.Context(), route)
	if err != nil || endpoint.BaseURL != "https://host.example/team/v2/pairing" {
		t.Fatal(err)
	}
	for _, tc := range []struct{ profile, want string }{
		{"https://host.example/team/", "device"},
		{"wss://host.example/team", "device"},
		{"https://host.example", ""},
		{"https://host.example/team?route=one", ""},
		{"https://host.example/t%65am", ""},
		{"https://host.example/Team", ""},
		{"https://host.example:8443/team", ""},
		{"https://other.example/team", ""},
	} {
		source := Source{Relays: relayprofile.Plan([]relayprofile.Candidate{{PublicURL: tc.profile, AccessKey: "device"}})}
		if service := source.bind(route, endpoint); service.bearer != tc.want || service.endpoint != endpoint {
			t.Errorf("wrong deployment grant for %s", tc.profile)
		}
	}
}

func TestDiscoveryDoesNotFollowRedirectsOrRetry(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusTemporaryRedirect, ErrUnavailable}, {http.StatusNotFound, ErrService},
		{http.StatusTooManyRequests, ErrBusy}, {http.StatusServiceUnavailable, ErrBusy},
		{http.StatusInternalServerError, ErrUnavailable}, {http.StatusOK, ErrService},
	} {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.Header().Set("Location", "/other")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, `{"pairing":{"/":"/v2/pairing"}}`+strings.Repeat(" ", maxDiscoveryBytes))
		}))
		directory := Directory{}
		route, err := directory.Route(server.URL)
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		_, err = directory.Resolve(t.Context(), route)
		server.Close()
		if !errors.Is(err, tc.want) || requests.Load() != 1 {
			t.Errorf("status %d: %v, requests %d", tc.status, err, requests.Load())
		}
	}
}

func TestDiscoveryBelongsToOfferGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPipe()
		p.automatic(45)
		pool, pinned := testPool(t, p)
		owner := publish(t)
		pool.Directory.transport = discoveryTransport(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		custom := Source{Frontend: "https://self.example"}
		done := make(chan error, 1)
		go func() {
			_, err := pool.Open(t.Context(), owner, custom, share.SinglePickup)
			done <- err
		}()
		synctest.Wait()
		if owner.PairingStatus().Phase != share.PairingRegistering || len(p.recorded()) != 0 {
			t.Fatal("discovery was not scoped to a pending offer")
		}
		next, err := pool.Open(t.Context(), owner, pinned, share.SinglePickup)
		if err != nil || !errors.Is(<-done, context.Canceled) {
			t.Fatal("replacement did not cancel discovery", err)
		}
		if _, err := owner.PairingCode(next); err != nil {
			t.Fatal("stale discovery retired replacement", err)
		}
		if _, err := pool.Open(t.Context(), owner, custom, share.SinglePickup); !errors.Is(err, ErrUnavailable) {
			t.Fatal("expected bounded discovery timeout", err)
		}
		if status := owner.PairingStatus(); status.Phase != share.PairingFailed || status.Problem != share.PairingUnavailable {
			t.Fatal("discovery failure restored the previous generation")
		}
		registration, err := pool.Start(owner, custom, share.SinglePickup)
		if err != nil || owner.PairingStatus().Phase != share.PairingRegistering {
			t.Fatal("Start waited for discovery", err)
		}
		owner.ClosePairing(registration.Generation())
		synctest.Wait()
		if owner.PairingStatus().Phase != share.PairingClosed {
			t.Fatal("late discovery overwrote explicit close")
		}
	})
}
