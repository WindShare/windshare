package pairing

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/engine/relayprofile"
)

func TestNativeAdmissionStaysOnItsBoundDeployment(t *testing.T) {
	const key = "device-credential"
	var forwarded atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forwarded.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer foreign.Close()
	var requests atomic.Int32
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/team/v2/pairing/sender" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("incorrect credential route")
		}
		http.Redirect(w, r, foreign.URL, http.StatusTemporaryRedirect)
	}))
	defer service.Close()
	profile := relayprofile.Candidate{PublicURL: service.URL + "/team/", Role: relayprofile.Account, AccessKey: key}
	device, err := Native(profile)
	if err != nil || device.BaseURL() != service.URL+"/team/v2/pairing" {
		t.Fatal("invalid device binding", err)
	}
	if strings.Contains(fmt.Sprintf("%#v", device), key) {
		t.Fatal("device credential printable")
	}
	if _, err = dial(t.Context(), device); !errors.Is(err, ErrUnavailable) || requests.Load() != 1 || forwarded.Load() != 0 {
		t.Fatal("pairing redirect followed or not sanitized", err)
	}
	for _, suffix := range []string{"/team?tenant=one", "/t%65am", "/team%2fother", "/team/../other"} {
		profile.PublicURL = service.URL + suffix
		if _, err := Native(profile); !errors.Is(err, ErrService) {
			t.Errorf("accepted unbound route %q", suffix)
		}
	}
}

func TestConnectionIdentityAndHandshakeErrors(t *testing.T) {
	a, b, c := newPipe(), newPipe(), newPipe()
	pool, _ := testPool(t, a, b, c)
	profile := relayprofile.Candidate{PublicURL: "https://node.example/deployment", AccessKey: "first"}
	one, err := Native(profile)
	if err != nil {
		t.Fatal(err)
	}
	profile.AccessKey = "second"
	two, err := Native(profile)
	if err != nil {
		t.Fatal(err)
	}
	anon, err := Anonymous(one.BaseURL())
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range []Service{one, two, anon, one} {
		conn, err := pool.acquire(t.Context(), service)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.drop()
	}
	if len(pool.active) != 3 {
		t.Fatal("connection crossed admission identity")
	}
	for code, want := range map[int]error{403: ErrDenied, 429: ErrBusy, 503: ErrBusy, 404: ErrUnavailable} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Error("anonymous sender sent authorization")
			}
			http.Error(w, "private failure", code)
		}))
		service, err := Anonymous(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, err = dial(t.Context(), service)
		server.Close()
		if !errors.Is(err, want) || strings.Contains(err.Error(), "private") {
			t.Errorf("unexpected error for %d: %v", code, err)
		}
	}
}
