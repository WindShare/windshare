package lanewriter

import (
	"bytes"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type passThroughSealer struct {
	seq atomic.Uint64
}

func (s *passThroughSealer) SealMessage(message protocolsession.Message) (protocolsession.SealedEnvelope, error) {
	plaintext, err := protocolsession.EncodeMessage(message)
	if err != nil {
		return protocolsession.SealedEnvelope{}, err
	}
	n := s.seq.Add(1)
	return protocolsession.SealedEnvelope{Sequence: n, Frame: plaintext}, nil
}

type failingSealer struct {
	err error
}

func (s failingSealer) SealMessage(protocolsession.Message) (protocolsession.SealedEnvelope, error) {
	return protocolsession.SealedEnvelope{}, s.err
}

type memoryPipe struct {
	mu     sync.Mutex
	inbox  [2]chan framechannel.Frame
	closed [2]bool
}

type memoryChannel struct {
	pipe  *memoryPipe
	index int
}

func newMemoryChannelPair() (*memoryChannel, *memoryChannel) {
	pipe := &memoryPipe{
		inbox: [2]chan framechannel.Frame{
			make(chan framechannel.Frame, 2_048),
			make(chan framechannel.Frame, 2_048),
		},
	}
	return &memoryChannel{pipe: pipe, index: 0}, &memoryChannel{pipe: pipe, index: 1}
}

func (c *memoryChannel) Send(_ context.Context, frame framechannel.Frame) error {
	c.pipe.mu.Lock()
	defer c.pipe.mu.Unlock()
	target := 1 - c.index
	if c.pipe.closed[c.index] || c.pipe.closed[target] {
		return io.ErrClosedPipe
	}
	c.pipe.inbox[target] <- bytes.Clone(frame)
	return nil
}

func (c *memoryChannel) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return c.Send(ctx, frame)
}

func (c *memoryChannel) Recv() <-chan framechannel.Frame {
	return c.pipe.inbox[c.index]
}

func (c *memoryChannel) State() framechannel.ChannelState {
	c.pipe.mu.Lock()
	defer c.pipe.mu.Unlock()
	if c.pipe.closed[c.index] {
		return framechannel.Closed
	}
	return framechannel.Open
}

func (c *memoryChannel) Close() error {
	c.pipe.mu.Lock()
	if !c.pipe.closed[c.index] {
		c.pipe.closed[c.index] = true
		close(c.pipe.inbox[c.index])
	}
	c.pipe.mu.Unlock()
	return nil
}

type blockingChannel struct {
	*memoryChannel
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	c.once.Do(func() { close(c.started) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.release:
		return c.memoryChannel.Send(ctx, frame)
	}
}

func (c *blockingChannel) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return c.Send(ctx, frame)
}

type scriptedSendChannel struct {
	*memoryChannel
	started chan struct{}
	once    sync.Once
	onSend  func(ctx context.Context) error
}

func (c *scriptedSendChannel) Send(ctx context.Context, _ framechannel.Frame) error {
	c.once.Do(func() { close(c.started) })
	return c.onSend(ctx)
}

func (w *Writer) queuedControlFramesLocked() int {
	total := 0
	for _, usage := range w.queue.controlUsage {
		total += usage.frames
	}
	return total
}

func newTestMessage(t *testing.T, kind protocolsession.MessageKind, opByte byte, body []byte) protocolsession.Message {
	t.Helper()
	if kind == protocolsession.MessageBlockFragment {
		fragments, err := contentflow.FragmentRecord(protocolsession.OperationID(opByte), body)
		if err != nil {
			t.Fatal(err)
		}
		return fragments[0]
	}
	var idPtr *protocolsession.OperationID
	if kind != protocolsession.MessageSessionTerminal && !kind.IsSessionControl() {
		id := protocolsession.OperationID(opByte)
		idPtr = &id
	}
	msg, err := protocolsession.NewMessage(kind, idPtr, body)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}
