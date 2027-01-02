package pairing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/pairing/wire"
)

var (
	ErrBlocked     = errors.New("pairing: recipient cannot accept pickup")
	ErrRefused     = errors.New("pairing: invalid or expired pickup code")
	ErrUncertain   = errors.New("pairing: pickup may have consumed the code")
	errRateLimited = fmt.Errorf("%w: pickup rate limited", ErrBusy)
)

// Each socket is owned by one conversation. Never enqueue a later proof
// or delivery on a replacement connection.
func writeJoin(ctx context.Context, conn socket, frame []byte) error {
	defer clear(frame)
	if err := ctx.Err(); err != nil {
		return err
	}
	send, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if conn.Write(send, websocket.MessageBinary, frame) != nil {
		return ErrUnavailable
	}
	return nil
}

func readJoin[T wire.JoinEvent](ctx context.Context, conn socket, timeout time.Duration) (T, error) {
	var zero T
	read, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	kind, data, err := conn.Read(read)
	defer clear(data)
	if errors.Is(err, websocket.ErrMessageTooBig) {
		return zero, wire.ErrFrame
	}
	if err != nil {
		return zero, ErrUnavailable
	}
	if kind != websocket.MessageBinary {
		return zero, wire.ErrFrame
	}
	event, err := wire.ParseJoinEvent(data)
	if err != nil {
		return zero, err
	}
	if refused, ok := event.(wire.Refused); ok {
		switch refused.Reason {
		case wire.Unavailable:
			return zero, ErrRefused
		case wire.RateLimited:
			return zero, errRateLimited
		default:
			return zero, ErrBusy
		}
	}
	expected, ok := event.(T)
	if !ok {
		return zero, wire.ErrFrame
	}
	return expected, nil
}
