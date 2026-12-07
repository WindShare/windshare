package receive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/internal/nativeconnectivity"
	"github.com/windshare/windshare/engine/internal/task"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestSessionReplaceContentGateAndPeerDemandRaces(t *testing.T) {
	t.Run("acquire during dial unblocks replacement relay content on relay-only", func(t *testing.T) {
		dial2Entered := make(chan struct{})
		releaseDial2 := make(chan struct{})
		h := newSessionReplaceHarness(t, ConnectivityRelayOnly, replaceHarnessHooks{
			onDial: func(ctx context.Context, gen int) {
				if gen == 2 {
					close(dial2Entered)
					select {
					case <-releaseDial2:
					case <-ctx.Done():
					}
				}
			},
		})

		gen1ID := h.waitConnected(protocolsession.ProtocolSessionID{})
		fileID := h.rootFileID()
		if h.contentReadyOpen() {
			t.Fatal("fresh browse-only session opened content gate prematurely")
		}

		h.dropGeneration(1)
		<-dial2Entered

		// Start a real preview while Session.replace is blocked in replacement dial,
		// plus a second concurrent lease so contentLeases reaches 2 before reconnect finishes.
		previewCh := make(chan previewStreamResult, 1)
		go func() {
			data, err := h.streamNote(h.ctx, fileID)
			previewCh <- previewStreamResult{data: data, err: err}
		}()
		h.waitContentLeasesAtLeast(1)

		extraLease, err := h.session.AcquireContent(h.ctx, nil)
		if err != nil {
			t.Fatalf("second mid-reconnect AcquireContent: %v", err)
		}
		defer extraLease.Release()
		if !h.contentReadyOpen() {
			t.Fatal("mid-reconnect AcquireContent did not open content gate")
		}

		close(releaseDial2)
		h.waitConnected(gen1ID)

		if !h.contentReadyOpen() {
			t.Fatal("Session.replace re-armed content gate while content leases were active")
		}
		select {
		case got := <-previewCh:
			if got.err != nil {
				t.Fatalf("mid-reconnect preview failed: %v", got.err)
			}
			if !bytes.Equal(got.data, h.payload) {
				t.Fatalf("preview payload = %q, want %q", got.data, h.payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mid-reconnect preview deadlocked on replacement relay admission")
		}
	})

	t.Run("acquire during dial upgrades replacement peer demand and streams content on auto", func(t *testing.T) {
		dial2Entered := make(chan struct{})
		releaseDial2 := make(chan struct{})
		h := newSessionReplaceHarness(t, ConnectivityAuto, replaceHarnessHooks{
			onDial: func(ctx context.Context, gen int) {
				if gen == 2 {
					close(dial2Entered)
					select {
					case <-releaseDial2:
					case <-ctx.Done():
					}
				}
			},
		})

		gen1ID := h.waitConnected(protocolsession.ProtocolSessionID{})
		fileID := h.rootFileID()

		h.dropGeneration(1)
		<-dial2Entered

		lease, err := h.session.AcquireContent(h.ctx, nil)
		if err != nil {
			t.Fatalf("AcquireContent during dial: %v", err)
		}
		defer lease.Release()
		close(releaseDial2)
		h.waitConnected(gen1ID)

		gen2Peer := h.peerForGeneration(2)
		if got := gen2Peer.lastDemand(); got != peerset.ContentDemand {
			t.Fatalf("gen2 peer demand = %v, want ContentDemand", got)
		}
		data, err := h.streamNote(h.ctx, fileID)
		if err != nil {
			t.Fatalf("preview after mid-dial AcquireContent: %v", err)
		}
		if !bytes.Equal(data, h.payload) {
			t.Fatalf("preview payload = %q, want %q", data, h.payload)
		}
		lease.Release()
		if got := gen2Peer.lastDemand(); got != peerset.BrowseDemand {
			t.Fatalf("gen2 peer demand after Release = %v, want BrowseDemand", got)
		}
	})

	t.Run("acquire during prepareGetConnectivity reconciles peer demand on replacement execution", func(t *testing.T) {
		peer2Entered := make(chan struct{})
		releasePeer2 := make(chan struct{})
		h := newSessionReplaceHarness(t, ConnectivityAuto, replaceHarnessHooks{
			onPeerStart: func(ctx context.Context, gen int) {
				if gen == 2 {
					close(peer2Entered)
					select {
					case <-releasePeer2:
					case <-ctx.Done():
					}
				}
			},
		})

		gen1ID := h.waitConnected(protocolsession.ProtocolSessionID{})
		fileID := h.rootFileID()

		h.dropGeneration(1)
		<-peer2Entered

		// Point A already saw contentLeases == 0; AcquireContent now targets the closed
		// gen1 peer while gen2 peer is still being created inside prepareGetConnectivity.
		lease, err := h.session.AcquireContent(h.ctx, nil)
		if err != nil {
			t.Fatalf("AcquireContent during prepareGetConnectivity: %v", err)
		}
		defer lease.Release()
		close(releasePeer2)
		h.waitConnected(gen1ID)

		gen2Peer := h.peerForGeneration(2)
		if got := gen2Peer.lastDemand(); got != peerset.ContentDemand {
			t.Fatalf("gen2 peer demand after prepareGetConnectivity race = %v, want ContentDemand", got)
		}
		data, err := h.streamNote(h.ctx, fileID)
		if err != nil {
			t.Fatalf("preview after prepareGetConnectivity race: %v", err)
		}
		if !bytes.Equal(data, h.payload) {
			t.Fatalf("preview payload = %q, want %q", data, h.payload)
		}
		lease.Release()
		if got := gen2Peer.lastDemand(); got != peerset.BrowseDemand {
			t.Fatalf("gen2 peer demand after Release = %v, want BrowseDemand", got)
		}
	})

	t.Run("release during dial re-arms browse-only gate and keeps peer at browse demand", func(t *testing.T) {
		dial2Entered := make(chan struct{})
		releaseDial2 := make(chan struct{})
		h := newSessionReplaceHarness(t, ConnectivityAuto, replaceHarnessHooks{
			onDial: func(ctx context.Context, gen int) {
				if gen == 2 {
					close(dial2Entered)
					select {
					case <-releaseDial2:
					case <-ctx.Done():
					}
				}
			},
		})

		gen1ID := h.waitConnected(protocolsession.ProtocolSessionID{})
		fileID := h.rootFileID()

		lease, err := h.session.AcquireContent(h.ctx, nil)
		if err != nil {
			t.Fatalf("initial AcquireContent: %v", err)
		}
		defer lease.Release()
		h.dropGeneration(1)
		<-dial2Entered

		// Drop the last lease during replacement dial so gen2 comes up browse-only.
		lease.Release()
		close(releaseDial2)
		h.waitConnected(gen1ID)

		if h.contentReadyOpen() {
			t.Fatal("idle replacement generation kept content gate open after mid-dial Release")
		}
		gen2Peer := h.peerForGeneration(2)
		if got := gen2Peer.lastDemand(); got != peerset.BrowseDemand {
			t.Fatalf("idle gen2 peer demand = %v, want BrowseDemand", got)
		}
		// A later preview must still open the re-armed gate cleanly and drop back to BrowseDemand.
		data, err := h.streamNote(h.ctx, fileID)
		if err != nil {
			t.Fatalf("post-rearm preview failed: %v", err)
		}
		if !bytes.Equal(data, h.payload) {
			t.Fatalf("preview payload = %q, want %q", data, h.payload)
		}
		if got := gen2Peer.lastDemand(); got != peerset.BrowseDemand {
			t.Fatalf("gen2 peer demand after preview completion = %v, want BrowseDemand", got)
		}
	})

	t.Run("release during prepareGetConnectivity downgrades replacement peer to browse demand", func(t *testing.T) {
		peer2Entered := make(chan struct{})
		releasePeer2 := make(chan struct{})
		h := newSessionReplaceHarness(t, ConnectivityAuto, replaceHarnessHooks{
			onPeerStart: func(ctx context.Context, gen int) {
				if gen == 2 {
					close(peer2Entered)
					select {
					case <-releasePeer2:
					case <-ctx.Done():
					}
				}
			},
		})

		gen1ID := h.waitConnected(protocolsession.ProtocolSessionID{})
		lease, err := h.session.AcquireContent(h.ctx, nil)
		if err != nil {
			t.Fatalf("initial AcquireContent: %v", err)
		}
		defer lease.Release()

		h.dropGeneration(1)
		<-peer2Entered

		// Point A saw contentLeases == 1, so prepareGetConnectivity started gen2 peer
		// with ContentDemand; Release now hits the closed gen1 peer before Point B.
		lease.Release()
		close(releasePeer2)
		h.waitConnected(gen1ID)

		gen2Peer := h.peerForGeneration(2)
		if got := gen2Peer.lastDemand(); got != peerset.BrowseDemand {
			t.Fatalf("gen2 peer demand after mid-prepareGetConnectivity Release = %v, want BrowseDemand", got)
		}
	})
}

type previewStreamResult struct {
	data []byte
	err  error
}

type replaceHarnessHooks struct {
	onDial      func(ctx context.Context, gen int)
	onPeerStart func(ctx context.Context, gen int)
}

type sessionReplaceHarness struct {
	t       *testing.T
	ctx     context.Context
	cancel  context.CancelFunc
	session *Session
	payload []byte
	notify  chan struct{}
	done    chan task.Completion[SessionResult]

	mu    sync.Mutex
	conns map[int][]*testRelayPipeConn
	peers map[int]*demandRecordingPeerAttempt
}

func newSessionReplaceHarness(t *testing.T, policy ConnectivityPolicy, hooks replaceHarnessHooks) *sessionReplaceHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	payload := []byte("hello from replacement generation\n")
	source := newInMemoryNoteSource(payload)

	catalogBudget, err := catalog.NewBudgetAccount("receive-session-replace-test", catalog.DefaultProcessBudgetLimits())
	if err != nil {
		t.Fatal(err)
	}
	cacheBudget, err := contentflow.NewProcessCacheBudget(contentflow.DefaultProcessBlockCacheBytes)
	if err != nil {
		t.Fatal(err)
	}
	revisions, err := content.NewHandlePool(content.HandlePoolConfig{
		Limits:     content.DefaultProcessCapacityLimits(),
		RetryAfter: content.DefaultCapacityRetryAfter,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = revisions.Close() })

	receiveCapacity, err := liveshare.NewReceiveCapacity(liveshare.ReceiveCapacityLimits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = receiveCapacity.Close() })

	prepared, err := liveshare.PrepareSender(ctx, liveshare.SenderConfig{
		Source:           source,
		Relays:           []string{"ws://memory.relay.example:8080"},
		ChunkSize:        catalog.MinChunkSize,
		RevisionCapacity: revisions,
		CatalogBudget:    catalogBudget,
		CacheBudget:      cacheBudget,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prepared.Close() })
	if err := prepared.AuthorizeRegistration(); err != nil {
		t.Fatal(err)
	}
	factory, err := prepared.NewRuntimeFactory(liveshare.RuntimeFactoryConfig{
		TerminalConnectivity: noopTestTerminalConnectivity{},
		PeerHandlers: sendersession.PeerHandlerFactoryFunc(func(sendersession.PeerSession) (sendersession.PeerHandler, error) {
			return noopTestPeerHandler{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = factory.Stop(context.Background(), "test cleanup") })

	h := &sessionReplaceHarness{
		t:       t,
		ctx:     ctx,
		cancel:  cancel,
		payload: payload,
		notify:  make(chan struct{}, 1),
		done:    make(chan task.Completion[SessionResult], 1),
		conns:   make(map[int][]*testRelayPipeConn),
		peers:   make(map[int]*demandRecordingPeerAttempt),
	}

	var dialSeq atomic.Int32
	var peerSeq atomic.Int32
	connectivity := nativeconnectivity.NewCapacity(nativepeer.AdmissionClock{Now: time.Now}, nil)
	deps := Dependencies{
		Capacity:     receiveCapacity,
		Connectivity: connectivity,
		ReceiverDial: func(dialCtx context.Context, _ relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
			gen := int(dialSeq.Add(1))
			if hooks.onDial != nil {
				hooks.onDial(dialCtx, gen)
			}
			if err := dialCtx.Err(); err != nil {
				return nil, err
			}
			senderCh, receiverCh := newTestFramePipe()
			go func() {
				if _, admitErr := factory.AdmitChannel(ctx, senderCh); admitErr != nil {
					_ = senderCh.Close()
				}
			}()
			conn := &testRelayPipeConn{
				descriptor: prepared.Registration().Descriptor,
				channel:    receiverCh,
				senderCh:   senderCh,
				done:       make(chan struct{}),
			}
			h.mu.Lock()
			h.conns[gen] = append(h.conns[gen], conn)
			h.mu.Unlock()
			return conn, nil
		},
		PeerFactory: func() (PeerStarter, error) {
			return testPeerStarterFunc(func(startCtx context.Context, _ *receiversession.Runtime) (receiverPeerAttempt, error) {
				gen := int(peerSeq.Add(1))
				if hooks.onPeerStart != nil {
					hooks.onPeerStart(startCtx, gen)
				}
				attempt := newDemandRecordingPeerAttempt()
				h.mu.Lock()
				h.peers[gen] = attempt
				h.mu.Unlock()
				return attempt, nil
			}), nil
		},
	}

	session, err := NewSession(SessionRequest{
		Capability:   prepared.Capability(),
		Connectivity: policy,
	}, deps)
	if err != nil {
		t.Fatal(err)
	}
	h.session = session

	control := task.Control{
		Random: rand.Reader,
		Now:    time.Now,
		StateChanged: func() {
			select {
			case h.notify <- struct{}{}:
			default:
			}
		},
		CleanupContext: func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 5*time.Second)
		},
	}
	go func() {
		h.done <- session.Run(ctx, control)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			t.Error("session did not shut down within timeout")
		}
	})
	return h
}

func (h *sessionReplaceHarness) waitConnected(previous protocolsession.ProtocolSessionID) protocolsession.ProtocolSessionID {
	h.t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		h.session.mu.Lock()
		state := h.session.state
		var current protocolsession.ProtocolSessionID
		if h.session.activeSession != nil && h.session.activeSession.runtime != nil {
			current = h.session.activeSession.runtime.ProtocolSessionID()
		}
		err := h.session.err
		h.session.mu.Unlock()

		if state == SessionConnected && !current.IsZero() && current != previous {
			return current
		}
		if state == SessionFailed || state == SessionStopped || state == SessionClosed {
			h.t.Fatalf("session ended before connecting: state=%v err=%v", state, err)
		}
		select {
		case <-h.notify:
		case <-deadline.C:
			h.t.Fatalf("timed out waiting for connected generation (prev=%x, state=%v)", previous[:4], state)
		}
	}
}

func (h *sessionReplaceHarness) waitContentLeasesAtLeast(want int) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.session.mu.Lock()
		got := h.session.contentLeases
		h.session.mu.Unlock()
		if got >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for contentLeases >= %d", want)
}

func (h *sessionReplaceHarness) contentReadyOpen() bool {
	h.session.mu.Lock()
	defer h.session.mu.Unlock()
	return h.session.contentReadyOpen
}

func (h *sessionReplaceHarness) dropGeneration(gen int) {
	h.t.Helper()
	h.mu.Lock()
	conns := append([]*testRelayPipeConn(nil), h.conns[gen]...)
	h.mu.Unlock()
	if len(conns) == 0 {
		h.t.Fatalf("no connections recorded for generation %d", gen)
	}
	for _, conn := range conns {
		_ = conn.Close()
		_ = conn.senderCh.Close()
	}
}

func (h *sessionReplaceHarness) peerForGeneration(gen int) *demandRecordingPeerAttempt {
	h.t.Helper()
	h.mu.Lock()
	peer := h.peers[gen]
	h.mu.Unlock()
	if peer == nil {
		h.t.Fatalf("no peer recorded for generation %d", gen)
	}
	return peer
}

func (h *sessionReplaceHarness) rootFileID() catalog.FileID {
	h.t.Helper()
	page, err := h.session.ListDirectoryPage(h.ctx, catalog.DirectoryID{}, 0, false)
	if err != nil {
		h.t.Fatalf("ListDirectoryPage root: %v", err)
	}
	if len(page.Entries) != 1 {
		h.t.Fatalf("root entries = %d, want 1", len(page.Entries))
	}
	id, ok := page.Entries[0].FileID()
	if !ok {
		h.t.Fatalf("root entry %+v is not a file", page.Entries[0])
	}
	return id
}

func (h *sessionReplaceHarness) streamNote(ctx context.Context, fileID catalog.FileID) ([]byte, error) {
	var buf bytes.Buffer
	err := h.session.StreamFilePreview(ctx, FilePreviewRequest{
		FileID:    fileID,
		Mode:      FilePreviewManual,
		AllowText: true,
	}, func(FilePreviewMeta) (io.Writer, error) {
		return &buf, nil
	})
	return buf.Bytes(), err
}

type testPeerStarterFunc func(context.Context, *receiversession.Runtime) (receiverPeerAttempt, error)

func (fn testPeerStarterFunc) Start(ctx context.Context, runtime *receiversession.Runtime) (receiverPeerAttempt, error) {
	return fn(ctx, runtime)
}

type demandRecordingPeerAttempt struct {
	*cliReceiverPeerAttempt
	mu      sync.Mutex
	demands []peerset.Demand
}

func newDemandRecordingPeerAttempt() *demandRecordingPeerAttempt {
	return &demandRecordingPeerAttempt{cliReceiverPeerAttempt: newCLIReceiverPeerAttempt()}
}

func (a *demandRecordingPeerAttempt) SetDemand(demand peerset.Demand) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.demands = append(a.demands, demand)
	return nil
}

func (a *demandRecordingPeerAttempt) lastDemand() peerset.Demand {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.demands) == 0 {
		return peerset.NoDemand
	}
	return a.demands[len(a.demands)-1]
}

type testFramePipe struct {
	sendMu     sync.RWMutex
	sendClosed bool
	send       chan framechannel.Frame
	recv       chan framechannel.Frame
	done       chan struct{}
	closed     chan struct{}
	once       sync.Once
}

func newTestFramePipe() (*testFramePipe, *testFramePipe) {
	aToB := make(chan framechannel.Frame, 64)
	bToA := make(chan framechannel.Frame, 64)
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	return &testFramePipe{send: aToB, recv: bToA, done: doneA, closed: doneB},
		&testFramePipe{send: bToA, recv: aToB, done: doneB, closed: doneA}
}

func (p *testFramePipe) Send(ctx context.Context, frame framechannel.Frame) error {
	copied := append(framechannel.Frame(nil), frame...)
	p.sendMu.RLock()
	defer p.sendMu.RUnlock()
	if p.sendClosed {
		return errors.New("pipe closed")
	}
	select {
	case <-p.done:
		return errors.New("pipe closed")
	case <-p.closed:
		return errors.New("peer closed")
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case <-p.done:
		return errors.New("pipe closed")
	case <-p.closed:
		return errors.New("peer closed")
	case <-ctx.Done():
		return ctx.Err()
	case p.send <- copied:
		return nil
	}
}

func (p *testFramePipe) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return p.Send(ctx, frame)
}
func (p *testFramePipe) Recv() <-chan framechannel.Frame { return p.recv }
func (p *testFramePipe) Done() <-chan struct{}           { return p.done }
func (p *testFramePipe) Err() error                      { return nil }
func (p *testFramePipe) State() framechannel.ChannelState {
	select {
	case <-p.done:
		return framechannel.Closed
	default:
		return framechannel.Open
	}
}
func (p *testFramePipe) Close() error {
	p.once.Do(func() {
		close(p.done)
		p.sendMu.Lock()
		p.sendClosed = true
		close(p.send)
		p.sendMu.Unlock()
	})
	return nil
}

type testRelayPipeConn struct {
	descriptor []byte
	channel    *testFramePipe
	senderCh   *testFramePipe
	done       chan struct{}
	once       sync.Once
}

func (*testRelayPipeConn) Endpoint() v2.RelayEndpoint              { return v2.RelayEndpoint{} }
func (c *testRelayPipeConn) Descriptor() []byte                    { return c.descriptor }
func (c *testRelayPipeConn) Channel() protocolsession.FrameChannel { return c.channel }
func (c *testRelayPipeConn) Done() <-chan struct{}                 { return c.done }
func (c *testRelayPipeConn) Err() error                            { return nil }
func (c *testRelayPipeConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		_ = c.channel.Close()
	})
	return nil
}

type noopTestTerminalConnectivity struct{}

func (noopTestTerminalConnectivity) StopRecovery()                 {}
func (noopTestTerminalConnectivity) Cleanup(context.Context) error { return nil }

type noopTestPeerHandler struct{}

func (noopTestPeerHandler) HandleMessage(context.Context, protocolsession.Operation, protocolsession.Message) error {
	return nil
}
func (noopTestPeerHandler) Cancel(context.Context, protocolsession.Operation) error { return nil }
func (noopTestPeerHandler) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}
func (noopTestPeerHandler) Run(ctx context.Context) error { <-ctx.Done(); return nil }
func (noopTestPeerHandler) Close()                        {}

type inMemoryNoteSource struct {
	payload  []byte
	modified catalog.ModifiedTime
	fileRef  catalog.SourceReference
	version  catalog.VersionCandidate
	rootFile catalog.NodeRecord
}

func newInMemoryNoteSource(payload []byte) *inMemoryNoteSource {
	modified, _ := catalog.NewModifiedTime(1_000, 0, catalog.TimePrecisionSeconds)
	fileRef, _ := catalog.NewSourceReference([]byte("mem:note.txt"))
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], 1)
	version, _ := catalog.NewVersionCandidate(raw[:])
	return &inMemoryNoteSource{
		payload:  append([]byte(nil), payload...),
		modified: modified,
		fileRef:  fileRef,
		version:  version,
	}
}

func (s *inMemoryNoteSource) OpenFileSource(_ context.Context, sc liveshare.FileSourceContext) (liveshare.FileSource, error) {
	id, err := sc.NewIdentity()
	if err != nil {
		return nil, err
	}
	fileID, err := catalog.FileIDFromBytes(id[:])
	if err != nil {
		return nil, err
	}
	sourceID, _ := catalog.NewSourceIdentity([]byte("mem:file:note"))
	s.rootFile, err = catalog.NewFileNodeRecord(
		fileID, sc.SyntheticRoot, "note.txt", s.fileRef, sourceID, s.version, uint64(len(s.payload)), s.modified,
	)
	return s, err
}

func (s *inMemoryNoteSource) SelectedRoots() []catalog.NodeRecord {
	return []catalog.NodeRecord{s.rootFile}
}

func (*inMemoryNoteSource) ScanDirectory(context.Context, catalog.ScanRequest) (catalog.ScanResult, error) {
	return catalog.ScanResult{}, catalog.ErrDirectoryStale
}

func (s *inMemoryNoteSource) OpenStable(_ context.Context, record catalog.NodeRecord) (content.StableFile, error) {
	if record.SourceReference() != s.fileRef {
		return nil, content.ErrRevisionStale
	}
	return &inMemoryStableFile{payload: s.payload, modified: s.modified}, nil
}

func (*inMemoryNoteSource) Close() error { return nil }

type inMemoryStableFile struct {
	payload  []byte
	modified catalog.ModifiedTime
}

func (f *inMemoryStableFile) ExactSize() uint64                  { return uint64(len(f.payload)) }
func (f *inMemoryStableFile) ModifiedTime() catalog.ModifiedTime { return f.modified }
func (*inMemoryStableFile) Verify(context.Context) error         { return nil }
func (*inMemoryStableFile) Close() error                         { return nil }
func (f *inMemoryStableFile) ReadAt(_ context.Context, dst []byte, offset uint64) (int, error) {
	if offset >= uint64(len(f.payload)) {
		return 0, io.EOF
	}
	n := copy(dst, f.payload[offset:])
	if n != len(dst) {
		return n, io.EOF
	}
	return n, nil
}
