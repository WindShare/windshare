package pairing

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/pairing/wire"
)

// A zero Pool owns no resources. A dial is shared too, so cancelling the
// first registration must not cancel another share's handshake.
type Pool struct {
	Directory      Directory
	CurrentAccount func() TicketSource
	mu             sync.Mutex
	active         map[Service]*connection
	connect        func(context.Context, Service) (socket, error)
}

type connection struct {
	pool    *Pool
	service Service
	refs    int // pool.mu
	ctx     context.Context
	cancel  context.CancelFunc
	ready   chan struct{}
	done    chan struct{}
	socket  socket
	dialErr error

	writer   chan struct{}
	sequence wire.Request // writer
	mu       sync.Mutex
	pending  map[wire.Request]chan wire.ControlReply
	routes   map[wire.Lease]chan wire.RoutedEvent
}

func (p *Pool) acquire(ctx context.Context, service Service) (*connection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	c := p.active[service]
	if c == nil || c.ctx.Err() != nil {
		if p.active == nil {
			p.active = make(map[Service]*connection)
		}
		lifetime, cancel := context.WithCancel(context.Background())
		c = &connection{
			pool: p, service: service, ctx: lifetime, cancel: cancel,
			ready: make(chan struct{}), done: make(chan struct{}),
			writer:  make(chan struct{}, 1),
			pending: make(map[wire.Request]chan wire.ControlReply),
			routes:  make(map[wire.Lease]chan wire.RoutedEvent),
		}
		p.active[service] = c
		go c.read()
	}
	c.refs++
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		c.drop()
		return nil, ctx.Err()
	case <-c.ready:
		if c.dialErr != nil {
			c.drop()
			return nil, c.dialErr
		}
		return c, nil
	}
}

func (c *connection) drop() {
	p := c.pool
	p.mu.Lock()
	c.refs--
	last := c.refs == 0
	if last && p.active[c.service] == c {
		delete(p.active, c.service)
	}
	p.mu.Unlock()
	if last {
		c.cancel()
		<-c.done
	}
}

// After an unanswered command, only a fresh socket can prove ownership.
// Siblings can still finish using this connection, including in-flight
// authorizations, without racing a concurrent replacement dial.
func (c *connection) retire() {
	p := c.pool
	p.mu.Lock()
	if p.active[c.service] == c {
		delete(p.active, c.service)
	}
	p.mu.Unlock()
	c.drop()
}

func (c *connection) read() {
	defer close(c.done)
	defer c.cancel()
	connect := c.pool.connect
	if connect == nil {
		connect = dial
	}
	c.socket, c.dialErr = connect(c.ctx, c.service)
	close(c.ready)
	if c.dialErr != nil {
		return
	}
	defer func() { _ = c.socket.CloseNow() }()
	for {
		kind, raw, err := c.socket.Read(c.ctx)
		if err != nil || kind != websocket.MessageBinary {
			return
		}
		event, err := wire.ParseSenderEvent(raw)
		clear(raw)
		if err != nil {
			return
		}
		c.dispatch(event)
	}
}

// A lease's queue is bounded independently of caller speed. Never block the
// reader on a departed offer or silently skip an authentication transition.
const inboxLimit = 16

var errInboxOverflow = errors.New("pairing: lease inbox overflow")

func (c *connection) bind(lease wire.Lease) (<-chan wire.RoutedEvent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.routes[lease] != nil {
		return nil, wire.ErrFrame
	}
	inbox := make(chan wire.RoutedEvent, inboxLimit)
	c.routes[lease] = inbox
	return inbox, nil
}

func (c *connection) unbind(lease wire.Lease) {
	c.mu.Lock()
	delete(c.routes, lease)
	c.mu.Unlock()
}

func (c *connection) dispatch(event wire.SenderEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch e := event.(type) {
	case wire.ControlReply:
		if wait := c.pending[e.RequestID()]; wait != nil {
			delete(c.pending, e.RequestID())
			wait <- e
		}
	case wire.RoutedEvent:
		if inbox := c.routes[e.Routing().Lease]; inbox != nil {
			select {
			case inbox <- e:
			default:
				delete(c.routes, e.Routing().Lease)
				close(inbox)
			}
		}
	}
}

const writeTimeout = 3 * time.Second

// Taking the writer precedes both request numbering and release of WSP2.
// coder/websocket treats context cancellation mid-write as a fatal socket
// error. Once handed off, the write has its own short connection deadline.
func (c *connection) write(ctx context.Context, build func() ([]byte, error)) error {
	select {
	case <-c.ctx.Done():
		return ErrUnavailable
	case <-ctx.Done():
		return ctx.Err()
	case c.writer <- struct{}{}:
	}
	defer func() { <-c.writer }()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if c.ctx.Err() != nil {
		return ErrUnavailable
	}
	data, err := build()
	if err != nil || data == nil {
		return err
	}
	defer clear(data)
	send, cancel := context.WithTimeout(c.ctx, writeTimeout)
	defer cancel()
	if c.socket.Write(send, websocket.MessageBinary, data) != nil {
		c.cancel()
		return ErrUnavailable
	}
	return nil
}
