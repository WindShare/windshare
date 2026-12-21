package relaysetup

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"
)

type tunnelFault int

const (
	dropHandshake tunnelFault = iota
	stallHandshake
	dropResponse
	origin407
)

func TestEnrollmentThroughTunnel(t *testing.T) {
	const relay, console = "https://relay.example", "https://console.example"
	for _, tc := range []struct {
		name, scheme string
		fault        tunnelFault
		problem      ConnectionProblem
		recovery     RecoveryAction
	}{
		{"interrupted handshake", "http", dropHandshake, problemUnreachable, RecoveryRestart},
		{"handshake timeout", "https", stallHandshake, problemTimeout, RecoveryRestart},
		{"lost enrollment response", "http", dropResponse, problemUnreachable, RecoveryContinue},
		{"407 inside tunnel", "https", origin407, "", RecoveryContinue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var server *httptest.Server
				var tunnels int
				server = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						_ = json.NewEncoder(w).Encode(discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: console})
						return
					}
					if r.Method != http.MethodConnect || r.Host != "console.example:443" {
						t.Errorf("unexpected request %s %s", r.Method, r.Host)
						return
					}
					tunnels++
					if err := tc.fault.serve(w, server.TLS); err != nil {
						t.Error(err)
					}
				}))
				transport := server.Client().Transport.(*http.Transport)
				transport.TLSHandshakeTimeout = time.Second
				transport.Proxy = func(req *http.Request) (*url.URL, error) {
					if req.Method == http.MethodGet {
						return nil, nil
					}
					return &url.URL{Scheme: tc.scheme, Host: "proxy.example:8080"}, nil
				}
				store := &memoryStore{saved: prior()}
				service := New(Dependencies{Store: store, Network: NewNetwork(transport)})
				_, err := service.Run(t.Context(), Request{URL: relay, DeviceName: "Laptop", Operation: AddProfile, TrustedConsoleOrigin: console}, nil)
				synctest.Wait()
				failure, ok := errors.AsType[*SetupError](err)
				if !ok || tunnels != 1 || ConnectionProblemOf(err) != tc.problem || failure.Recovery.Action != tc.recovery {
					t.Fatalf("tunnels=%d problem=%q err=%v", tunnels, ConnectionProblemOf(err), err)
				}
				sent := tc.fault == dropResponse || tc.fault == origin407
				if definitelyUnsent(err) == sent || (store.saved.PendingFor(relay) != nil) != sent {
					t.Fatalf("sent=%t pending=%t err=%v", sent, store.saved.PendingFor(relay) != nil, err)
				}
				if tc.fault == origin407 {
					if _, ok := errors.AsType[*apiFailure](err); !ok {
						t.Fatalf("lost application response: %v", err)
					}
				} else if !failure.SuggestAccessKey() {
					t.Fatal("missing key alternative after connection failure")
				}
			})
		})
	}
}

func (fault tunnelFault) serve(w http.ResponseWriter, config *tls.Config) error {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return err
	}
	switch fault {
	case dropHandshake:
		// Wait for the ClientHello so the failure is unambiguously inside the tunnel.
		_, err := io.CopyN(io.Discard, conn, 1)
		return err
	case stallHandshake:
		_, err := io.Copy(io.Discard, conn)
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	}
	target := tls.Server(conn, config)
	post, err := http.ReadRequest(bufio.NewReader(target))
	if err != nil {
		return err
	}
	defer post.Body.Close()
	if post.Method != http.MethodPost || post.URL.Path != enrollmentEndpoint {
		return errors.New("expected enrollment inside tunnel")
	}
	if _, err := io.Copy(io.Discard, post.Body); err != nil {
		return err
	}
	if fault == origin407 {
		_, err = io.WriteString(target, "HTTP/1.1 407 Proxy Authentication Required\r\nConnection: close\r\n\r\n{\"error\":\"invalid_name\"}")
	}
	return err
}
