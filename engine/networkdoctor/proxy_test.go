package networkdoctor

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/transport/relayv2"
)

type testProxy struct {
	*proxyroute.Transport
	address *url.URL
}

func (p testProxy) RoundTrip(req *http.Request) (*http.Response, error) {
	return p.Transport.RoundTrip(proxyroute.Bind(req, p.address))
}

func TestRelay407IdentifiesRespondingHop(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private reply", http.StatusProxyAuthRequired)
	}))
	direct := server.Client().Transport.(*http.Transport)
	proxy := testProxy{
		Transport: proxyroute.NewTransport(direct.Clone(), time.Second),
		address:   &url.URL{Scheme: "http", Host: "proxy.invalid", User: url.UserPassword("user", "private-password")},
	}
	defer proxy.CloseIdleConnections()
	target := relayTarget{address: "https://relay.invalid/private?ticket=private", source: SavedRelay, profileNumber: 2}
	for _, tc := range []struct {
		transport http.RoundTripper
		reason    Reason
		proxyCode int
		relayCode int
	}{
		{proxy, ProxyAuth, http.StatusProxyAuthRequired, 0},
		{direct, WebSocketRejected, 0, http.StatusProxyAuthRequired},
	} {
		got := probeRelay(t.Context(), target, tc.transport)
		if got.Status != Failed || got.Reason != tc.reason || got.ProxyStatus != tc.proxyCode || got.HTTPStatus != tc.relayCode ||
			got.Source != SavedRelay || got.ProfileNumber != 2 || got.Target != "relay.invalid" {
			t.Fatalf("unexpected rejection: %+v", got)
		}
		data, err := json.Marshal(got)
		if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), "proxy.invalid") {
			t.Fatal("disclosed private dial details", err)
		}
	}
}

func TestRelayDNSFailureIdentifiesUnresolvedHop(t *testing.T) {
	target := relayTarget{address: "https://relay.invalid", source: SavedRelay}
	for _, scheme := range []string{"", "http", "https", "socks5", "socks5h"} {
		var proxy *url.URL
		want := DNSFailed
		if scheme != "" {
			proxy = &url.URL{Scheme: scheme, Host: "proxy.invalid:9876"}
			want = ProxyDNSFailed
		}
		base := &http.Transport{DialContext: func(_ context.Context, network, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			dns := &net.DNSError{Name: host, Err: "no such host", IsNotFound: true}
			return nil, &net.OpError{Op: "dial", Net: network, Err: dns}
		}}
		tr := testProxy{Transport: proxyroute.NewTransport(base, time.Second), address: proxy}
		got := probeRelay(t.Context(), target, tr)
		tr.CloseIdleConnections()
		if got.Status != Failed || got.Reason != want || got.Target != "relay.invalid" || got.HTTPStatus != 0 || got.ProxyStatus != 0 {
			t.Errorf("proxy scheme %q: want %s, got %+v", scheme, want, got)
		}
	}
}

func TestRelayFailuresPreserveHopAndStage(t *testing.T) {
	proxyDial := func(err error) error {
		return proxyroute.ConnectFailure(&net.OpError{Op: "proxyconnect", Err: err})
	}
	for _, tc := range []struct {
		cause error
		stage string
		want  Reason
	}{
		{&proxyroute.Failure{Problem: proxyroute.Certificate}, "tls", ProxyCertificate},
		{x509.UnknownAuthorityError{}, "tls", TLSFailed},
		{&proxyroute.Failure{Problem: proxyroute.Configuration}, "", ProxyConfig},
		{&proxyroute.Failure{Problem: proxyroute.Connection}, "tcp", ProxyConnection},
		{proxyDial(context.Canceled), "", Canceled},
		{proxyDial(context.DeadlineExceeded), "", TimedOut},
		{proxyDial(os.ErrPermission), "tcp", PermissionDenied},
		{errors.Join(proxyDial(&net.DNSError{}), errors.New("direct failure")), "", DNSFailed},
		{errors.New("refused"), "tcp", TCPFailed},
		{errors.Join(proxyroute.Rejection(http.StatusProxyAuthRequired), errors.New("direct failure")), "", WebSocketFailed},
	} {
		got := relayResult(&relayv2.WebSocketDialError{Cause: tc.cause}, tc.stage)
		if got.Status != Failed || got.Reason != tc.want || got.ProxyStatus != 0 || got.HTTPStatus != 0 {
			t.Errorf("want %s, got %+v", tc.want, got)
		}
	}
}

func TestDirectoryDiagnosisRequiresMirrorAgreement(t *testing.T) {
	n := signedNetwork(t)
	n.Directory.Embedded = nil
	n.Directory.Mirrors = []string{"https://a.example", "https://b.example"}
	d := Doctor{source: state{}, Network: func() (*networkconfig.Config, error) { return n, nil }, Settings: func() (relayconfig.Config, error) {
		return relayconfig.Config{Profiles: []relayprofile.Candidate{}}, nil
	}}
	auth := proxyroute.Rejection(http.StatusProxyAuthRequired)
	for _, tc := range []struct {
		other error
		want  Reason
	}{
		{auth, ProxyAuth},
		{errors.New("direct mirror offline"), DirectoryRefreshFailed},
		{nodedirectory.ErrSignature, DirectoryRejected},
	} {
		n.Directory.Fetch = func(req *http.Request) ([]byte, error) {
			if req.URL.Host == "a.example" {
				return nil, auth
			}
			return nil, tc.other
		}
		report := d.Run(t.Context(), true)
		if report.HasErrors() || checkFor(t, report, Directory) != (Check{Kind: Directory, Status: Failed, Reason: tc.want}) ||
			checkFor(t, report, Relay) != skipped(Relay, tc.want) {
			t.Fatalf("want %s, got %+v", tc.want, report)
		}
	}
}
