package relayv2_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestSenderKeepsBearerOnTheConfirmedMount(t *testing.T) {
	type request struct{ path, route, auth string }
	var mu sync.Mutex
	var requests []request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, request{r.URL.EscapedPath(), r.URL.Query().Get("route"), r.Header.Get("Authorization")})
		mu.Unlock()
		// An Origin refusal terminates the initial upgrade, so the trace
		// contains no ordinary same-target retries.
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	raw := server.URL + "/é%2Fx?route=one"
	saved, err := relayconfig.Decode(strings.NewReader(`{"profiles":[{"url":"` + raw + `","access_key":"original"}],"active_relays":["` + raw + `"],"configured_relays_only":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relayconfig.ShareIntent(saved, nil); !errors.Is(err, relayconfig.ErrConfig) {
		t.Fatal("unconfirmed credential was available for registration")
	}
	repair := saved.MountRepairs()[0]
	confirm := relayconfig.PreferenceEdit{Action: "confirm-previous", Value: repair.Reference}
	if err := confirm.Apply(&saved); err != nil {
		t.Fatal(err)
	}
	fixture, err := newRelayProtocolFixture()
	if err != nil {
		t.Fatal(err)
	}
	dial := func(override ...string) {
		t.Helper()
		intent, err := relayconfig.ShareIntent(saved, override)
		if err != nil || len(intent.Candidates()) != 1 {
			t.Fatal("expected one target", err)
		}
		reg := intent.Candidates()[0].Registration()
		sender, err := relayset.NewSenderLifecycle(relayset.SenderLifecycleConfig{
			Origin:     "https://share.example",
			Candidate:  relayset.Candidate{PublicURL: reg.PublicURL, Authorization: reg.Authorization},
			HTTPClient: server.Client(), Fresh: fixture.init, ResumeToken: fixture.resumeToken,
			PrivateKey: fixture.privateKey, Descriptor: fixture.descriptor,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), relayScenarioTimeout)
		defer cancel()
		err = sender.WaitReady(ctx)
		if cleanup := sender.Cleanup(ctx); cleanup != nil {
			t.Fatal(cleanup)
		}
		if upgrade, ok := errors.AsType[*relayv2.WebSocketDialError](err); !ok || upgrade.StatusCode != http.StatusForbidden {
			t.Fatal("registration did not reach the test ingress", err)
		}
	}
	dial()
	dial(raw)
	dial(server.URL + "/é/x?route=two")
	saved, err = saved.ReplaceIdentity(saved.CredentialProfile(raw, "separate"))
	if err != nil {
		t.Fatal(err)
	}
	dial(raw)
	want := []request{
		{"/%C3%A9/x/v2/ws", "one", "Bearer original"},
		{"/%C3%A9%2Fx/v2/ws", "one", ""},
		{"/%C3%A9/x/v2/ws", "two", ""},
		{"/%C3%A9%2Fx/v2/ws", "one", "Bearer separate"},
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(requests, want) {
		t.Fatalf("unexpected authorization or fallback across %d requests", len(requests))
	}
}
