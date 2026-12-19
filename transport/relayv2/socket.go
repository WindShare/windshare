package relayv2

import (
	"context"
	"errors"
	"io"

	"github.com/coder/websocket"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

// BinarySocket is the narrow WebSocket surface owned by this protocol
// consumer. A coder WebSocket satisfies it directly.
type BinarySocket interface {
	Read(context.Context) (websocket.MessageType, []byte, error)
	Write(context.Context, websocket.MessageType, []byte) error
	Close(websocket.StatusCode, string) error
	SetReadLimit(int64)
}

// SocketError exposes a closed transport while retaining the I/O cause for diagnostics.
type SocketError struct {
	Cause error
}

func (err *SocketError) Error() string { return ErrClosed.Error() }

func (err *SocketError) Is(target error) bool { return err != nil && target == ErrClosed }

func (err *SocketError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Cause
}

func socketFailure(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &SocketError{Cause: err}
}

func readBinary(ctx context.Context, socket BinarySocket) ([]byte, error) {
	kind, encoded, err := socket.Read(ctx)
	if err != nil {
		return nil, socketFailure(err)
	}
	if kind != websocket.MessageBinary {
		return nil, ErrProtocol
	}
	return encoded, nil
}

func writeBinary(ctx context.Context, socket BinarySocket, encoded []byte) error {
	return socketFailure(socket.Write(ctx, websocket.MessageBinary, encoded))
}

const maxPostRegistrationFrameBytes = v2.OpaqueRouteHeaderBytes + v2.MaxOpaqueCiphertextBytes

// streamingBinarySocket is optionally implemented by BinarySocket values (such
// as *websocket.Conn) that expose a per-message io.Reader, allowing readLoop to
// read directly into a reusable scratch buffer instead of growing a new slice
// through io.ReadAll on every frame.
type streamingBinarySocket interface {
	Reader(context.Context) (websocket.MessageType, io.Reader, error)
}

func readFrameInto(ctx context.Context, socket streamingBinarySocket, scratch []byte) (websocket.MessageType, []byte, error) {
	messageType, reader, err := socket.Reader(ctx)
	if err != nil {
		return 0, nil, socketFailure(err)
	}
	n := 0
	for n < len(scratch) {
		readN, readErr := reader.Read(scratch[n:])
		n += readN
		if readErr == io.EOF {
			return messageType, scratch[:n], nil
		}
		if readErr != nil {
			return 0, nil, socketFailure(readErr)
		}
	}
	// Probe for any trailing byte past scratch; oversized streaming frames
	// return ErrProtocol instead of truncating or reallocating.
	var overflow [1]byte
	for {
		extra, readErr := reader.Read(overflow[:])
		if extra == 0 && readErr == nil {
			continue
		}
		if extra == 0 && readErr == io.EOF {
			return messageType, scratch[:n], nil
		}
		if readErr != nil && readErr != io.EOF {
			return 0, nil, socketFailure(readErr)
		}
		return 0, nil, ErrProtocol
	}
}
