package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

func TestDatagramExchangeLocalSourceAndCancellation(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		body := make([]byte, 100)
		n, source, readErr := server.ReadFromUDP(body)
		if readErr == nil {
			_, _ = server.WriteToUDP(body[:n], source)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	body, err := DatagramExchange(ctx, netip.MustParseAddr("127.0.0.1"), server.LocalAddr().(*net.UDPAddr).AddrPort(), []byte{1, 2, 3})
	if err != nil || len(body) != 3 {
		t.Fatal(body, err)
	}
	<-done
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if _, err = DatagramExchange(cancelled, netip.MustParseAddr("127.0.0.1"), server.LocalAddr().(*net.UDPAddr).AddrPort(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled dial: %v", err)
	}
}
func TestSOAPHTTPDoesNotFollowRedirectOrUseProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/redirect" {
			http.Redirect(w, req, "http://8.8.8.8/control", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte("<Envelope><Body><GetExternalIPAddressResponse><NewExternalIPAddress>8.8.8.8</NewExternalIPAddress></GetExternalIPAddressResponse></Body></Envelope>"))
	}))
	defer server.Close()
	req := request()
	req.Endpoint.Local = netip.MustParseAddrPort("127.0.0.1:4000")
	u := &UPnP{Service: Service{URL: server.URL, Gateway: netip.MustParseAddr("127.0.0.1"), Egress: "7", Type: WANIPv1}}
	result, err := u.call(context.Background(), req, "GetExternalIPAddress", nil)
	if err != nil || result["NewExternalIPAddress"] != "8.8.8.8" {
		t.Fatal(result, err)
	}
	u.Service.URL = server.URL + "/redirect"
	if _, err = u.call(context.Background(), req, "GetExternalIPAddress", nil); err == nil {
		t.Fatal("redirect accepted")
	}
}

func TestDatagramCanceledAfterDialDoesNotWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		cancel()
		_, err := exchangeAndClose(ctx, conn, []byte{1})
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if n, err := peer.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("expected socket closure without a request, received %d bytes, err = %v", n, err)
		}
	})
}

func TestDatagramExchangeCancellation(t *testing.T) {
	for _, stage := range []string{"write", "read"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, peer := net.Pipe()
				defer peer.Close()
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				result := make(chan error, 1)
				go func() {
					_, err := exchangeAndClose(ctx, conn, []byte{1})
					result <- err
				}()
				if stage == "read" {
					if _, err := peer.Read(make([]byte, 1)); err != nil {
						t.Fatal(err)
					}
				}
				// Wait for the intended I/O to block before withdrawing demand.
				synctest.Wait()
				start := time.Now()
				cancel()
				if err := <-result; !errors.Is(err, context.Canceled) || !time.Now().Equal(start) {
					t.Fatalf("cancellation took %v, err = %v", time.Since(start), err)
				}
			})
		})
	}
}

func TestDatagramExchangeDeadlineAndPeerError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := exchangeAndClose(ctx, conn, []byte{1}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline: %v", err)
		}

		conn, peer = net.Pipe()
		_ = peer.Close()
		if _, err := exchangeAndClose(t.Context(), conn, []byte{1}); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("independent peer failure: %v", err)
		}
	})
}
