package pairing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/engine/internal/nativeconnectivity"
	"github.com/windshare/windshare/engine/internal/share"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/relayprofile"
)

// Keep the real publication, lifetime and scheduler inside the virtual
// clock. File serving and relay discovery have no role in a pickup.
type publication struct {
	share.Prepared
	capability link.Link
}

func (p publication) Capability() link.Link      { return p.capability }
func (publication) AuthorizeRegistration() error { return nil }
func (publication) Close() error                 { return nil }
func (publication) SelectedRootSummary() liveshare.SelectedRootSummary {
	return liveshare.SelectedRootSummary{}
}
func (publication) StartRootPrefetch() {}
func (publication) NewRuntimeFactory(liveshare.RuntimeFactoryConfig) (share.SessionFactory, error) {
	return idleFactory{}, nil
}

type idleFactory struct{ share.SessionFactory }

func (idleFactory) Stop(context.Context, string) error { return nil }

type idlePeers struct{ share.Peers }

func (idlePeers) Close(context.Context) error { return nil }

type idleRelays struct{ share.Relays }

func (idleRelays) Cleanup(context.Context) error   { return nil }
func (idleRelays) WaitReady(context.Context) error { return nil }
func (idleRelays) ReadyRelayURL() string           { return "https://files.example" }
func (idleRelays) Accept(ctx context.Context) (protocolsession.FrameChannel, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func publish(t *testing.T) *share.Controller {
	t.Helper()
	capability, err := link.NewSenderAuthenticated(make([]byte, link.ReadSecretBytes), make([]byte, ed25519.PublicKeySize), []string{idleRelays{}.ReadyRelayURL()})
	if err != nil {
		t.Fatal(err)
	}
	controller := share.NewController()
	stream, err := diagnostics.NewStream(64, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done; stream.Close() })
	go func() {
		defer close(done)
		share.Run(ctx, share.Request{
			Relays:      []relayprofile.Registration{{PublicURL: idleRelays{}.ReadyRelayURL()}},
			Diagnostics: stream.Sink(),
		}, share.Dependencies{
			Controller: controller,
			Control: task.Control{
				ID: "sender", Now: time.Now, Random: rand.Reader,
				CleanupContext: func() (context.Context, context.CancelFunc) {
					return context.WithTimeout(context.Background(), time.Second)
				},
				WhileRunning: func(decide func()) bool { decide(); return true },
				Emit:         func(task.Event) bool { return true },
			},
			Prepare: func(context.Context, liveshare.SenderConfig) (share.Prepared, error) {
				return publication{capability: capability}, nil
			},
			Relays: func(context.Context, []string, relayset.SenderFactory) (share.Relays, error) {
				return idleRelays{}, nil
			},
			Peers:       func(nativeconnectivity.SenderConfig) (share.Peers, error) { return idlePeers{}, nil },
			PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
		})
	}()
	if _, err := controller.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	return controller
}

type pipe struct {
	mu       sync.Mutex
	incoming chan []byte
	commands [][]byte
	closed   atomic.Bool
	reply    func([]byte) []byte
}

// Only the service half needs a fixture encoder. Real wsrelay exercises
// the other side of these bytes in integration/relayv2.
const (
	registerOp    = 0x01
	activateOp    = 0x02
	renewOp       = 0x03
	resumeOp      = 0x04
	releaseOp     = 0x05
	answerOp      = 0x10
	deliverOp     = 0x11
	finishOp      = 0x14
	reservedReply = 0x41
	liveReply     = 0x42
	releasedReply = 0x43
	rejectedReply = 0x44
	incomingEvent = 0x50
	proofEvent    = 0x51
	receiptEvent  = 0x55

	frameHeader   = 2
	requestHeader = frameHeader + 4
	leaseBytes    = 3 + 32
)

func newPipe() *pipe { return &pipe{incoming: make(chan []byte, 32)} }
func (p *pipe) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case data := <-p.incoming:
		if data == nil {
			return 0, nil, io.EOF
		}
		return websocket.MessageBinary, data, nil
	}
}
func (p *pipe) Write(_ context.Context, _ websocket.MessageType, data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.commands = append(p.commands, bytes.Clone(data))
	if p.reply != nil {
		if b := p.reply(data); b != nil {
			p.incoming <- b
		}
	}
	return nil
}
func (p *pipe) CloseNow() error { p.closed.Store(true); return nil }

func (p *pipe) recorded() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.commands)
}

func (p *pipe) reject(kind byte, reason byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	normal := p.reply
	p.reply = func(cmd []byte) []byte {
		if cmd[1] == kind {
			return controlReply(cmd, rejectedReply, reason)
		}
		return normal(cmd)
	}
}

func controlReply(command []byte, kind byte, body ...byte) []byte {
	return append(append([]byte{1, kind}, command[frameHeader:requestHeader]...), body...)
}

func (p *pipe) automatic(ttl uint16) {
	var slot byte
	p.reply = func(command []byte) []byte {
		switch command[1] {
		case registerOp:
			slot++
			lease := append([]byte("042"), bytes.Repeat([]byte{slot}, 32)...)
			return controlReply(command, reservedReply, lease...)
		case activateOp, renewOp, resumeOp:
			return controlReply(command, liveReply, binary.BigEndian.AppendUint16(nil, ttl)...)
		case releaseOp:
			return controlReply(command, releasedReply)
		}
		return nil
	}
}

func testPool(t *testing.T, pipes ...*pipe) (*Pool, Source) {
	t.Helper()
	network := networkendpoint.PickupNetwork{Primary: "https://test.example", Service: "https://test.example/pair"}
	connect := func(context.Context, Service) (socket, error) {
		if len(pipes) == 0 {
			t.Error("unexpected pairing dial")
			return nil, ErrDenied
		}
		next := pipes[0]
		pipes = pipes[1:]
		return next, nil
	}
	return &Pool{connect: connect, Directory: Directory{network: network}}, Source{Frontend: network.Primary}
}

func selfHosted(pool *Pool) Source {
	pool.Directory.transport = discoveryTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"pairing":{"/":"/pair"}}`))}, nil
	})
	return Source{Frontend: "https://self.example"}
}
