package gateway

import (
	"context"
	"errors"
	"io"
	"net"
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
				err := <-result
				if errors.Is(err, errDatagramNotSent) != (stage == "write") {
					t.Fatalf("wrong send evidence for %s: %v", stage, err)
				}
				if !errors.Is(err, context.Canceled) || !time.Now().Equal(start) {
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
