package relayv2

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/coder/websocket"
)

// BinarySocket has one serial reader. Read may lend its result until the next
// Read, so callers retaining a message beyond that point must make a copy.
type BinarySocket interface {
	Read(context.Context) (websocket.MessageType, []byte, error)
	Write(context.Context, websocket.MessageType, []byte) error
	Close(websocket.StatusCode, string) error
	// CloseNow releases the connection without waiting for a peer close frame.
	CloseNow() error
	SetReadLimit(int64)
}

// BufferedSocket reuses message storage across reads on one relay connection.
// Decorators can embed it and intercept Read throughout registration and delivery.
// Do not copy it after the first read. Copies would share mutable frame storage.
type BufferedSocket struct {
	*websocket.Conn
	frame bytes.Buffer
}

// Read lends the message until the next read on this socket.
func (s *BufferedSocket) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	kind, reader, err := s.Reader(ctx)
	if err != nil {
		return 0, nil, err
	}
	// Read through EOF so the connection enforces SetReadLimit, sends status
	// 1009 and retains ErrMessageTooBig exactly as it does for Conn.Read.
	s.frame.Reset()
	if _, err := s.frame.ReadFrom(reader); err != nil {
		return 0, nil, err
	}
	return kind, slices.Clip(s.frame.Bytes()), nil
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
