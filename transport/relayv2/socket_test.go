package relayv2

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/framechannel"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

func TestQueuedWriteAndLinkReportSameSocketFailure(t *testing.T) {
	const closeReason = "remote close reason"
	cause := websocket.CloseError{Code: websocket.StatusNormalClosure, Reason: closeReason}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	link := newTestLink(ctx, writeFailureSocket{BinarySocket: newScriptedSocket(), cause: cause}, false)
	t.Cleanup(func() { link.stop(nil) })
	channel := installGrantedChannel(link, relaySessionID(1))
	go link.writeLoop()

	sendErr := channel.Send(ctx, framechannel.Frame("outgoing"))
	select {
	case <-link.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !errors.Is(sendErr, ErrClosed) || !errors.Is(sendErr, cause) || strings.Contains(sendErr.Error(), closeReason) {
		t.Fatalf("send returned %v, want a safe closed-socket error with the original cause", sendErr)
	}
	if linkErr := link.Err(); sendErr != linkErr {
		t.Fatalf("send error = %v, link error = %v, want same failure", sendErr, linkErr)
	}
}

// Embedding Conn promotes Reader. It must never bypass a decorator's Read.
type observedReadSocket struct {
	*websocket.Conn
	reads *atomic.Int32
}

func (s *observedReadSocket) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	kind, frame, err := s.Conn.Read(ctx)
	if err == nil {
		s.reads.Add(1)
	}
	return kind, frame, err
}

type stopSocket struct {
	*scriptedSocket
	immediate, graceful int
}

func (s *stopSocket) CloseNow() error {
	s.immediate++
	return s.scriptedSocket.CloseNow()
}

func (s *stopSocket) Close(code websocket.StatusCode, reason string) error {
	s.graceful++
	return s.scriptedSocket.Close(code, reason)
}

func stopOnScriptedSocket(t *testing.T, socket *scriptedSocket, stopID v2.StopID) (StopResult, error) {
	t.Helper()
	fixture := newClientFixture(t)
	observed := &stopSocket{scriptedSocket: socket}
	result, err := Stop(t.Context(), StopConfig{
		RelayBaseURL: "https://relay.example", ShareID: fixture.fresh.ShareID,
		ShareInstance: fixture.fresh.ShareInstance, PKHash: fixture.fresh.PKHash,
		StopID: stopID, SenderPrivateKey: fixture.privateKey,
		Dial: DialOptions{SocketDialer: func(context.Context, string, http.Header) (BinarySocket, error) {
			return observed, nil
		}},
	})
	if observed.immediate != 1 || observed.graceful != 0 {
		t.Fatalf("STOP socket release: immediate=%d graceful=%d, result=%v err=%v", observed.immediate, observed.graceful, result, err)
	}
	return result, err
}

func TestStopReleasesSocketAndValidatesReceipt(t *testing.T) {
	stopID := v2.StopID{1}
	for _, tc := range []struct {
		name    string
		receipt v2.StopID
	}{
		{"confirmed", stopID},
		{"unrelated", v2.StopID{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := newScriptedSocket()
			socket.respond(challengeFrame(t, v2.ChallengeStop))
			frame, err := (v2.Stopped{StopID: tc.receipt}).MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			socket.respond(frame)
			result, err := stopOnScriptedSocket(t, socket, stopID)
			if tc.receipt == stopID {
				if result != StopRevoked || err != nil {
					t.Fatalf("confirmed STOP = %v, %v", result, err)
				}
			} else if result != 0 || !errors.Is(err, ErrProtocol) {
				t.Fatalf("unrelated receipt = %v, %v", result, err)
			}
		})
	}
}

func TestStopReleasesSocketOnReadTimeout(t *testing.T) {
	socket := newScriptedSocket()
	socket.reads <- scriptedMessage{err: context.DeadlineExceeded}
	result, err := stopOnScriptedSocket(t, socket, v2.StopID{1})
	if result != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed out STOP = %v, %v", result, err)
	}
}

func TestRelaySocketReadContract(t *testing.T) {
	t.Run("buffered", func(t *testing.T) {
		checkRelaySocketReads(t, DialOptions{})
	})
	t.Run("decorated", func(t *testing.T) {
		var reads atomic.Int32
		checkRelaySocketReads(t, DialOptions{SocketDialer: func(ctx context.Context, target string, headers http.Header) (BinarySocket, error) {
			conn, _, err := websocket.Dial(ctx, target, &websocket.DialOptions{HTTPHeader: headers})
			if err != nil {
				return nil, err
			}
			return &observedReadSocket{Conn: conn, reads: &reads}, nil
		}})
		if got := reads.Load(); got != 3 {
			t.Fatalf("observed %d successful reads, want descriptor and both data frames", got)
		}
	})
}

func checkRelaySocketReads(t *testing.T, options DialOptions) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	id := relaySessionID(3)
	descriptor, err := (v2.DescriptorDelivery{RelaySessionID: id, Object: []byte("descriptor")}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	messages := [][]byte{descriptor}
	payloads := [][]byte{
		bytes.Repeat([]byte{0x11}, v2.MaxOpaqueCiphertextBytes),
		bytes.Repeat([]byte{0x22}, v2.MaxOpaqueCiphertextBytes),
	}
	for _, data := range payloads {
		wire, err := (v2.OpaqueRoute{RelaySessionID: id, Ciphertext: data}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, wire)
	}
	// A valid prefix followed by one extra byte must reach the WebSocket
	// limit, even after receiving a full-size frame.
	oversized := append(bytes.Clone(messages[1]), 0xff)
	messages = append(messages, oversized)
	url, peerResult := serveRelayMessages(t, ctx, messages)
	receiver, err := DialReceiver(ctx, ReceiverConfig{RelayBaseURL: url, ShareID: v2.ShareID{1}, Dial: options})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-receiver.Done():
	}
	if err := receiver.Err(); !errors.Is(err, ErrClosed) || !errors.Is(err, websocket.ErrMessageTooBig) || errors.Is(err, ErrProtocol) {
		t.Fatalf("oversize message lost retryable socket failure: %v", err)
	}
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case err := <-peerResult:
		if websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
			t.Fatalf("peer saw %v, want message-too-big close", err)
		}
	}
	// Delaying consumption until all reads have finished exposes borrowed
	// storage escaping into either the descriptor or the asynchronous queue.
	if string(receiver.Descriptor()) != "descriptor" {
		t.Fatal("descriptor changed after socket reuse")
	}
	for i, want := range payloads {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case got := <-receiver.Channel().Recv():
			if !bytes.Equal(got, want) {
				t.Fatalf("frame %d changed after socket reuse", i)
			}
		}
	}
}

func serveRelayMessages(t *testing.T, ctx context.Context, messages [][]byte) (string, <-chan error) {
	t.Helper()
	peerResult := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			peerResult <- err
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(ctx); err != nil {
			peerResult <- err
			return
		}
		for _, message := range messages {
			if err := conn.Write(ctx, websocket.MessageBinary, message); err != nil {
				peerResult <- err
				return
			}
		}
		_, _, err = conn.Read(ctx)
		peerResult <- err
	}))
	t.Cleanup(server.Close)
	return server.URL, peerResult
}

func TestPrepareSendDoesNotAliasCallerFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	link := newTestLink(ctx, newScriptedSocket(), false)
	t.Cleanup(func() { link.stop(nil) })
	channel := installGrantedChannel(link, relaySessionID(5))

	callerFrame := bytes.Repeat([]byte{0x42}, 1024)
	expected := bytes.Clone(callerFrame)
	req, err := channel.prepareSend(ctx, callerFrame, false)
	if err != nil {
		t.Fatalf("prepareSend failed: %v", err)
	}
	// Mutating callerFrame after prepareSend must not alter the serialized route.
	clear(callerFrame)

	route, err := v2.ParseOpaqueRoute(req.data)
	if err != nil {
		t.Fatalf("ParseOpaqueRoute failed: %v", err)
	}
	if !bytes.Equal(route.Ciphertext, expected) {
		t.Fatalf("serialized route aliased caller frame buffer")
	}
}

func BenchmarkPrepareSend64KiB(b *testing.B) {
	ctx := b.Context()
	link := newTestLink(ctx, newScriptedSocket(), false)
	b.Cleanup(func() { link.stop(nil) })
	channel := installGrantedChannel(link, relaySessionID(9))
	frame := framechannel.Frame(bytes.Repeat([]byte{0x5a}, v2.MaxOpaqueCiphertextBytes))

	b.ReportAllocs()
	b.SetBytes(int64(len(frame)))
	for b.Loop() {
		req, err := channel.prepareSend(ctx, frame, false)
		if err != nil || len(req.data) != maxPostRegistrationFrameBytes {
			b.Fatalf("unexpected prepareSend result: err=%v", err)
		}
	}
}
