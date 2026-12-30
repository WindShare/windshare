package proxyroute

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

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
