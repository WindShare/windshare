package relayv2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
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

type scriptedStreamMessage struct {
	kind   websocket.MessageType
	reader io.Reader
	err    error
}

type scriptedStreamingSocket struct {
	*scriptedSocket
	streams chan scriptedStreamMessage
}

func newScriptedStreamingSocket() *scriptedStreamingSocket {
	return &scriptedStreamingSocket{
		scriptedSocket: newScriptedSocket(),
		streams:        make(chan scriptedStreamMessage, 16),
	}
}

func (s *scriptedStreamingSocket) Reader(ctx context.Context) (websocket.MessageType, io.Reader, error) {
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case msg := <-s.streams:
		return msg.kind, msg.reader, msg.err
	}
}

type chunkedReader struct {
	data          []byte
	chunk         int
	err           error
	eofAt         bool
	zeroBeforeEOF int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		if r.zeroBeforeEOF > 0 {
			r.zeroBeforeEOF--
			return 0, nil
		}
		if r.err != nil {
			return 0, r.err
		}
		return 0, io.EOF
	}
	n := min(len(p), len(r.data))
	if r.chunk > 0 && n > r.chunk {
		n = r.chunk
	}
	copy(p[:n], r.data[:n])
	r.data = r.data[n:]
	if len(r.data) == 0 && r.eofAt {
		if r.err != nil {
			return n, r.err
		}
		return n, io.EOF
	}
	return n, nil
}

func TestReadFrameIntoBoundariesAndErrors(t *testing.T) {
	t.Run("chunked max size frame", func(t *testing.T) {
		sock := newScriptedStreamingSocket()
		payload := bytes.Repeat([]byte{0xab}, v2.MaxOpaqueCiphertextBytes)
		encoded, err := (v2.OpaqueRoute{RelaySessionID: relaySessionID(7), Ciphertext: payload}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		sock.streams <- scriptedStreamMessage{
			kind:   websocket.MessageBinary,
			reader: &chunkedReader{data: encoded, chunk: 1021},
		}
		scratch := make([]byte, maxPostRegistrationFrameBytes)
		kind, got, err := readFrameInto(t.Context(), sock, scratch)
		if err != nil {
			t.Fatalf("readFrameInto failed: %v", err)
		}
		if kind != websocket.MessageBinary || !bytes.Equal(got, encoded) {
			t.Fatalf("unexpected frame: kind=%v len=%d want=%d", kind, len(got), len(encoded))
		}
	})

	t.Run("overflow by one byte returns ErrProtocol", func(t *testing.T) {
		for _, eofAt := range []bool{false, true} {
			sock := newScriptedStreamingSocket()
			oversize := make([]byte, maxPostRegistrationFrameBytes+1)
			sock.streams <- scriptedStreamMessage{
				kind:   websocket.MessageBinary,
				reader: &chunkedReader{data: oversize, chunk: 4096, eofAt: eofAt},
			}
			scratch := make([]byte, maxPostRegistrationFrameBytes)
			_, _, err := readFrameInto(t.Context(), sock, scratch)
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("eofAt=%v: err = %v, want ErrProtocol", eofAt, err)
			}
		}
	})

	t.Run("reader error wrapped as SocketError", func(t *testing.T) {
		sock := newScriptedStreamingSocket()
		cause := errors.New("boom")
		sock.streams <- scriptedStreamMessage{
			kind:   websocket.MessageBinary,
			reader: &chunkedReader{data: []byte("partial"), chunk: 7, err: cause},
		}
		scratch := make([]byte, maxPostRegistrationFrameBytes)
		_, _, err := readFrameInto(t.Context(), sock, scratch)
		if !errors.Is(err, ErrClosed) || !errors.Is(err, cause) {
			t.Fatalf("err = %v, want wrapped ErrClosed + cause", err)
		}
	})

	t.Run("zero-byte frame", func(t *testing.T) {
		sock := newScriptedStreamingSocket()
		sock.streams <- scriptedStreamMessage{
			kind:   websocket.MessageBinary,
			reader: bytes.NewReader(nil),
		}
		scratch := make([]byte, maxPostRegistrationFrameBytes)
		kind, got, err := readFrameInto(t.Context(), sock, scratch)
		if err != nil || kind != websocket.MessageBinary || len(got) != 0 {
			t.Fatalf("got (%v, %d, %v), want (MessageBinary, 0, nil)", kind, len(got), err)
		}
	})

	t.Run("overflow probe tolerates zero-byte nil-error read", func(t *testing.T) {
		sock := newScriptedStreamingSocket()
		full := bytes.Repeat([]byte{0x5a}, maxPostRegistrationFrameBytes)
		sock.streams <- scriptedStreamMessage{
			kind:   websocket.MessageBinary,
			reader: &chunkedReader{data: full, chunk: 8192, zeroBeforeEOF: 2},
		}
		scratch := make([]byte, maxPostRegistrationFrameBytes)
		kind, got, err := readFrameInto(t.Context(), sock, scratch)
		if err != nil {
			t.Fatalf("readFrameInto failed: %v", err)
		}
		if kind != websocket.MessageBinary || !bytes.Equal(got, full) {
			t.Fatalf("unexpected frame: kind=%v len=%d want=%d", kind, len(got), len(full))
		}
	})
}

func TestStreamingReadLoopDoesNotAliasConsecutiveFrames(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	sock := newScriptedStreamingSocket()
	link := newTestLink(ctx, sock, false)
	t.Cleanup(func() { link.stop(nil) })
	channel := installGrantedChannel(link, relaySessionID(3))

	firstPayload := bytes.Repeat([]byte{0x11}, 4096)
	secondPayload := bytes.Repeat([]byte{0x22}, 4096)
	firstWire, err := (v2.OpaqueRoute{RelaySessionID: channel.id, Ciphertext: firstPayload}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	secondWire, err := (v2.OpaqueRoute{RelaySessionID: channel.id, Ciphertext: secondPayload}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}

	sock.streams <- scriptedStreamMessage{kind: websocket.MessageBinary, reader: &chunkedReader{data: firstWire, chunk: 333}}
	sock.streams <- scriptedStreamMessage{kind: websocket.MessageBinary, reader: &chunkedReader{data: secondWire, chunk: 555}}
	go link.readLoop()

	gotFirst := <-channel.Recv()
	gotSecond := <-channel.Recv()
	if !bytes.Equal(gotFirst, firstPayload) {
		t.Fatalf("first received frame was corrupted after second frame reused scratch buffer")
	}
	if !bytes.Equal(gotSecond, secondPayload) {
		t.Fatalf("second received frame mismatch")
	}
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
