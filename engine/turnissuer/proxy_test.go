package turnissuer

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/windshare/windshare/connectivity/proxyroute"
	d "github.com/windshare/windshare/core/diagnostics"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestIssuersUseSharedProxyTransportByDefault(t *testing.T) {
	// The process snapshot may already be in use by other shares. Changing
	// environment variables here would make the test depend on execution order.
	r := testResolver(t, nil, nil, nil, Options{})
	if r.options.HTTP.Transport != proxyroute.DefaultTransport() {
		t.Fatal("TURN requests bypass the native proxy policy")
	}
}

func TestProxyFailuresStayLocalToRemoteIssuers(t *testing.T) {
	stream, err := d.NewStream(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	trace := turngrant.Trace{Sink: stream.Sink()}
	client := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return nil, &proxyroute.Failure{Problem: proxyroute.Configuration}
		}
		return nil, fmt.Errorf("private-proxy-detail: %w", proxyroute.Rejection(http.StatusProxyAuthRequired))
	})}
	pending := relayprofile.Candidate{PublicURL: "https://pending.example", AccessKey: "private-key"}
	known := relayprofile.Candidate{PublicURL: "https://known.example", AccessKey: "private-key", ManagedTurn: true}
	options := Options{HTTP: client, Trace: trace}
	probe := testResolver(t, nil, []relayprofile.Registration{pending.Registration()}, []relayprofile.Candidate{pending}, options)
	probe.probes.Wait()
	manual := []relayconfig.TURNService{
		staticService("local"),
		{ID: "cloud", Kind: relayconfig.TURNCloudflare, KeyID: "private-key", APIToken: "private-token"},
	}
	r := testResolver(t, manual, []relayprofile.Registration{known.Registration()}, []relayprofile.Candidate{known}, options)
	result := r.Issue(t.Context(), turngrant.IssueRequest{Trace: trace, Mode: p.TURNAll})
	if len(result.Credentials) != 1 || result.Credentials[0].ServiceID != "local" {
		t.Fatal("proxy failure suppressed an independent grant")
	}
	stream.Close()
	want := map[string]string{
		probe.sources[0].ID: "proxy_config",
		r.sources[2].ID:     "proxy_auth",
		"cloud":             "proxy_auth",
	}
	for record := range stream.Records() {
		fields := record.Payload()
		id := fields.Get("service_id").Text()
		problem := fields.Get("connection_problem").Text()
		if problem == "" || problem != want[id] || (problem == "proxy_auth" && fields.Get("proxy_status").Uint() != http.StatusProxyAuthRequired) {
			t.Fatalf("unexpected proxy diagnosis for %s: %s", id, problem)
		}
		delete(want, id)
		if data, err := json.Marshal(fields); err != nil || strings.Contains(string(data), "private-") {
			t.Fatal("diagnostics must suppress raw proxy errors and credentials")
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing proxy diagnoses: %v", want)
	}
}
