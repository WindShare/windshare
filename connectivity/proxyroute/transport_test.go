package proxyroute

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestEnvironmentTransportChoosesEachNextHopOnce(t *testing.T) {
	settings := map[string]string{
		"ALL_PROXY":  "http://fallback.example:3128",
		"HTTP_PROXY": "http://forward.example:8080",
		"NO_PROXY":   "excluded.example",
	}
	stop := errors.New("observed next hop")
	dials := make(chan string, 3)
	tr := newEnvironment(&http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials <- addr
		return nil, stop
	}}, func(k string) string { return settings[k] })
	defer tr.CloseIdleConnections()
	clear(settings)
	for _, tc := range []struct {
		target, want string
		proxied      bool
	}{
		{"https://relay.example/v2/ws", "fallback.example:3128", true},
		{"http://relay.example", "forward.example:8080", true},
		{"https://excluded.example", "excluded.example:443", false},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.target, nil)
		_, err := tr.RoundTrip(req)
		if !errors.Is(err, stop) || (ConnectFailure(err) != nil) != tc.proxied {
			t.Fatalf("%s: %v", tc.target, err)
		}
		if len(dials) != 1 || <-dials != tc.want {
			t.Fatalf("%s: expected only %s", tc.target, tc.want)
		}
	}
}

func TestProxyCancellationDuringDial(t *testing.T) {
	// Client.Do wraps a proxy rejection. Extracting just the rejection loses
	// the identity of the request error that canceled this dial.
	other := &url.Error{Op: "Get", URL: "https://private.example", Err: Rejection(http.StatusProxyAuthRequired)}
	for _, tc := range []struct{ proxy, target string }{
		{"http", "http"},
		{"http", "https"},
		{"socks5", "https"},
		{"socks5h", "https"},
	} {
		t.Run(tc.proxy+"/"+tc.target, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			release := make(chan struct{})
			defer close(release)
			tr := NewTransport(&http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
				cancel(other)
				<-release
				return nil, context.Canceled
			}}, time.Second)
			defer tr.CloseIdleConnections()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, tc.target+"://relay.example", nil)
			_, err := tr.RoundTrip(Bind(req, &url.URL{Scheme: tc.proxy, Host: "proxy.example:8080"}))
			requireProxyCancellation(t, err, other, other.URL)
		})
	}
}

func TestCONNECTCancellation(t *testing.T) {
	// A cancellation can carry an error from a different attempt. It cannot
	// establish that this request's proxy failed.
	other := &net.OpError{Op: "proxyconnect", Err: errors.New("private cause")}
	for _, tc := range []struct {
		cause    error
		tunneled bool
	}{
		{context.Canceled, false},
		{other, false},
		{other, true},
	} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			release := make(chan struct{})
			defer close(release)
			var proxy *httptest.Server
			proxy = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect {
					t.Errorf("unexpected request: %s", r.Method)
				}
				if tc.tunneled {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
					if _, err := http.ReadRequest(bufio.NewReader(tls.Server(conn, proxy.TLS))); err != nil {
						t.Error(err)
						return
					}
				}
				cancel(tc.cause)
				<-release
			}))
			tr := NewTransport(proxy.Client().Transport.(*http.Transport).Clone(), time.Second)
			defer tr.CloseIdleConnections()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com", nil)
			_, err := tr.RoundTrip(Bind(req, &url.URL{Scheme: "http", Host: "proxy.example:8080"}))
			requireProxyCancellation(t, err, tc.cause, "private cause")
		})
	}
}

func requireProxyCancellation(t *testing.T, err, cause error, private string) {
	t.Helper()
	if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || strings.Contains(err.Error(), private) {
		t.Fatalf("lost or exposed cancellation cause: %v", err)
	}
	if OnlyFailure(err) != nil || ConnectFailure(err) != nil || SharedFailure([]error{Rejection(http.StatusBadGateway), err}) != nil {
		t.Fatalf("cancellation blamed the proxy: %v", err)
	}
}

func TestLateCONNECTResponseDuringRetry(t *testing.T) {
	// net/http can leave a losing dial alive for the pool. Deliver its
	// response between the retry's CONNECT and the retry's timeout.
	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	retry := t.Context()
	var state connectState
	trace := state.trace()
	trace.GetConn("proxy")
	state.beginHandshake(first)
	trace.GotConn(httptrace.GotConnInfo{Reused: true})
	if state.awaitingResponse() {
		t.Fatal("a pooled connection inherited an outstanding CONNECT")
	}
	trace.GetConn("proxy")
	if state.awaitingResponse() {
		t.Fatal("the retry inherited an outstanding CONNECT")
	}
	state.beginHandshake(retry)
	if err := state.finishHandshake(first, http.StatusOK); err != nil {
		t.Fatal(err)
	}
	if !state.awaitingResponse() {
		t.Fatal("a late CONNECT reply cleared the retry's handshake")
	}
}

func TestCONNECTBudget(t *testing.T) {
	for _, complete := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			const budget = 4 * time.Second
			closed := make(chan time.Time, 1)
			var proxy *httptest.Server
			proxy = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect {
					t.Error("expected CONNECT")
					return
				}
				c, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				if !complete {
					_, _ = io.Copy(io.Discard, c)
					closed <- time.Now()
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
				target := tls.Server(c, proxy.TLS)
				if _, err := http.ReadRequest(bufio.NewReader(target)); err != nil {
					t.Error(err)
					return
				}
				time.Sleep(2 * budget)
				_, _ = io.WriteString(target, "HTTP/1.1 204 No Content\r\n\r\n")
			}))
			tr := NewTransport(proxy.Client().Transport.(*http.Transport).Clone(), budget)
			defer tr.CloseIdleConnections()
			ctx := t.Context()
			if !complete {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com", nil)
			start := time.Now()
			resp, err := tr.RoundTrip(Bind(req, &url.URL{Scheme: "http", Host: "proxy.example:8080"}))
			if complete {
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
				t.Fatal("caller deadline", err, time.Since(start))
			}
			if f := OnlyFailure(err); f == nil || f.Problem != Connection {
				t.Fatalf("lost CONNECT timeout diagnosis: %v", err)
			}
			if elapsed := (<-closed).Sub(start); elapsed > budget {
				t.Fatalf("CONNECT lasted %s", elapsed)
			}
		})
	}
}

func TestSOCKSHandshakeOutlivingRequestIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 4 * time.Second
		closed := make(chan error, 1)
		transport := NewTransport(&http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "proxy.example:1080" {
				t.Errorf("unexpected dial %s", addr)
			}
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				var hello [3]byte
				if _, err := io.ReadFull(server, hello[:]); err != nil {
					closed <- err
					return
				}
				_, err := server.Read(hello[:])
				closed <- err
			}()
			return client, nil
		}}, budget)
		defer transport.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://relay.example", nil)
		start := time.Now()
		_, err := transport.RoundTrip(Bind(req, &url.URL{Scheme: "socks5h", Host: "proxy.example"}))
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Fatal("caller deadline", err, time.Since(start))
		}
		select {
		case err := <-closed:
			if !errors.Is(err, io.EOF) || time.Since(start) > budget {
				t.Fatal("SOCKS socket not retired at deadline", err, time.Since(start))
			}
		case <-time.After(budget):
			t.Fatal("abandoned SOCKS handshake survived its budget")
		}
	})
}

func TestSOCKSDeadlineEndsWithHandshakeAndPoolsFollowProxy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = time.Second
		dials := make(chan string, 4)
		tr := NewTransport(&http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials <- addr
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				if addr != "relay.example:80" {
					if err := acceptSOCKS(server); err != nil {
						t.Error(err)
						return
					}
				}
				r := bufio.NewReader(server)
				for {
					if _, err := http.ReadRequest(r); err != nil {
						return
					}
					// A slow target response must survive the SOCKS handshake deadline.
					time.Sleep(2 * budget)
					if _, err := io.WriteString(server, "HTTP/1.1 204 No Content\r\n\r\n"); err != nil {
						return
					}
				}
			}()
			return client, nil
		}}, budget)
		defer tr.CloseIdleConnections()
		for _, host := range []string{"a.example", "a.example", "", "b.example"} {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://relay.example", nil)
			if host != "" {
				req = Bind(req, &url.URL{Scheme: "socks5", Host: host})
			}
			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
		}
		if len(dials) != 3 {
			t.Fatalf("expected one dial per route, got %d", len(dials))
		}
		for _, want := range []string{"a.example:1080", "relay.example:80", "b.example:1080"} {
			if got := <-dials; got != want {
				t.Fatalf("expected %s, got %s", want, got)
			}
		}
	})
}

func TestSOCKSIgnoresBaseCustomTLSDialers(t *testing.T) {
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	serverTLS := fixture.TLS.Clone()
	clientTLS := fixture.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	fixture.Close()

	for _, hook := range []string{"DialTLSContext", "DialTLS"} {
		t.Run(hook, func(t *testing.T) {
			var socksDials atomic.Int32
			base := &http.Transport{
				TLSClientConfig: clientTLS.Clone(),
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if addr != "proxy.example:1080" {
						t.Errorf("unexpected direct dial %s", addr)
					}
					socksDials.Add(1)
					client, server := net.Pipe()
					go func() {
						defer server.Close()
						if err := acceptSOCKS(server); err != nil {
							t.Error(err)
							return
						}
						tlsConn := tls.Server(server, serverTLS)
						if _, err := http.ReadRequest(bufio.NewReader(tlsConn)); err != nil {
							t.Error(err)
							return
						}
						_, _ = io.WriteString(tlsConn, "HTTP/1.1 204 No Content\r\n\r\n")
					}()
					return client, nil
				},
			}
			if hook == "DialTLSContext" {
				base.DialTLSContext = func(context.Context, string, string) (net.Conn, error) {
					t.Error("DialTLSContext bypassed SOCKS")
					return nil, errors.New("unexpected DialTLSContext")
				}
			} else {
				// Populate the deprecated DialTLS hook dynamically so the test covers
				// the legacy bypass without referencing a deprecated identifier.
				reflect.ValueOf(base).Elem().FieldByName("DialTLS").Set(reflect.ValueOf(func(string, string) (net.Conn, error) {
					t.Error("DialTLS bypassed SOCKS")
					return nil, errors.New("unexpected DialTLS")
				}))
			}

			tr := NewTransport(base, time.Second)
			defer tr.CloseIdleConnections()
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com", nil)
			resp, err := tr.RoundTrip(Bind(req, &url.URL{Scheme: "socks5h", Host: "proxy.example"}))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent || socksDials.Load() != 1 {
				t.Fatalf("status=%d socksDials=%d", resp.StatusCode, socksDials.Load())
			}
		})
	}
}

func acceptSOCKS(server net.Conn) error {
	var b [5]byte
	if _, err := io.ReadFull(server, b[:3]); err != nil {
		return err
	}
	if _, err := server.Write([]byte{5, 0}); err != nil {
		return err
	}
	if _, err := io.ReadFull(server, b[:]); err != nil {
		return err
	}
	if b[3] != 3 {
		return errors.New("target hostname was not forwarded")
	}
	if _, err := io.CopyN(io.Discard, server, int64(b[4])+2); err != nil {
		return err
	}
	_, err := server.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80})
	return err
}

func TestHTTPSProxyCertificateBelongsToFailingHop(t *testing.T) {
	var tunnels atomic.Int32
	proxy := httptest.NewUnstartedServer(nil)
	proxy.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect {
			t.Errorf("unexpected request %s", req.Method)
			return
		}
		tunnels.Add(1)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		// The proxy's trusted certificate does not cover relay.invalid.
		_ = tls.Server(conn, proxy.TLS).Handshake()
	})
	proxy.StartTLS()
	defer proxy.Close()
	addr, _ := url.Parse(proxy.URL)
	addr.User = url.UserPassword("user", "proxy-secret")
	request := func(base *http.Transport) error {
		t.Helper()
		tr := NewTransport(base, time.Second)
		defer tr.CloseIdleConnections()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://relay.invalid", nil)
		_, err := tr.RoundTrip(Bind(req, addr))
		if _, ok := errors.AsType[*tls.CertificateVerificationError](err); !ok {
			t.Fatalf("missing verification failure: %v", err)
		}
		return err
	}
	outer := request(&http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}})
	if f := OnlyFailure(outer); !f.RequiresAction() || f.Problem != Certificate || tunnels.Load() != 0 || strings.Contains(outer.Error(), "proxy-secret") {
		t.Fatalf("proxy certificate rejection: %v, CONNECTs=%d", outer, tunnels.Load())
	}
	inner := request(proxy.Client().Transport.(*http.Transport).Clone())
	if ConnectFailure(inner) != nil || tunnels.Load() != 1 {
		t.Fatalf("target certificate rejection: %v, CONNECTs=%d", inner, tunnels.Load())
	}
}

func TestProxyDiagnosisRequiresAgreementAcrossAttempts(t *testing.T) {
	auth := Rejection(http.StatusProxyAuthRequired)
	for _, other := range []error{nil, errors.New("direct failure"), Rejection(http.StatusServiceUnavailable)} {
		for _, order := range [][]error{{auth, other, auth}, {other, auth, auth}} {
			if SharedFailure(order) != nil {
				t.Errorf("mixed results blamed the proxy: %v", order)
			}
		}
	}
}

func TestProxyFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		op, reason string
		want       Problem
	}{
		{"socks connect", "username/password authentication failed", Authentication},
		{"socks connect", "unsupported authentication method 9", Authentication},
		{"socks connect", "unexpected protocol version 1", Configuration},
		{"proxyconnect", "refused", Connection},
	} {
		err := &net.OpError{Op: tc.op, Err: errors.New(tc.reason)}
		f := ConnectFailure(err)
		if f == nil || f.Problem != tc.want || !errors.Is(f, err) {
			t.Fatal(tc, f)
		}
	}
	const secret = "private-token"
	req := httptest.NewRequest(http.MethodGet, "https://relay.example", nil)
	if _, err := Select(func(*http.Request) (*url.URL, error) { return nil, errors.New(secret) }, req); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("selection failure leaked", err)
	}
	for _, scheme := range []string{"http", "https"} {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusProxyAuthRequired)
		}))
		addr, _ := url.Parse(proxy.URL)
		tr := NewTransport(&http.Transport{}, time.Second)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, scheme+"://relay.example", nil)
		_, err := tr.RoundTrip(Bind(req, addr))
		tr.CloseIdleConnections()
		proxy.Close()
		f := ConnectFailure(err)
		if f == nil || f.Status != http.StatusProxyAuthRequired || f.Problem != Authentication {
			t.Fatal(scheme, err)
		}
	}
}
