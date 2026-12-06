package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/contentflow"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
)

func makeValidPNGBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 7), G: uint8(y * 11), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeFrameBombGIFBytes(width, height uint16, frames int) []byte {
	var buf bytes.Buffer
	buf.WriteString("GIF89a")
	var dims [4]byte
	binary.LittleEndian.PutUint16(dims[0:2], width)
	binary.LittleEndian.PutUint16(dims[2:4], height)
	buf.Write(dims[:])
	buf.Write([]byte{0x00, 0x00, 0x00})
	for range frames {
		buf.WriteByte(0x2c)
		var desc [9]byte
		binary.LittleEndian.PutUint16(desc[4:6], width)
		binary.LittleEndian.PutUint16(desc[6:8], height)
		buf.Write(desc[:])
		buf.WriteByte(0x02)
		buf.Write([]byte{0x01, 0x00, 0x00})
	}
	buf.WriteByte(0x3b)
	return buf.Bytes()
}

func TestHostDesktopReceivePreviewEndToEndAndSecurity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sourceRoot := t.TempDir()
	sharedDir := filepath.Join(sourceRoot, "album")
	if err := os.MkdirAll(sharedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	photoBytes := makeValidPNGBytes(t, 48, 32)
	// Exceed 256 KiB with multi-byte Chinese characters so truncation hits mid-character.
	longLogBytes := []byte(strings.Repeat("中文日志记录 WindShare 预览测试\n", 10_000))
	binaryBytes := []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01, 0x02, 0x03}
	bombGifBytes := makeFrameBombGIFBytes(2000, 2000, 12)

	for name, data := range map[string][]byte{
		"photo.png":   photoBytes,
		"long.log":    longLogBytes,
		"app.bin":     binaryBytes,
		"bomb.gif":    bombGifBytes,
		"drifted.txt": []byte("before modification"),
	} {
		if err := os.WriteFile(filepath.Join(sharedDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	catalogBudget, err := catalog.NewBudgetAccount("preview-sender", catalog.DefaultProcessBudgetLimits())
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

	prepared, err := liveshare.PrepareSender(ctx, liveshare.SenderConfig{
		Source:           filesystem.ShareSource([]string{sharedDir}),
		Relays:           []string{"ws://memory.relay.example:8080"},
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
		TerminalConnectivity: e2eNoopTerminal{},
		PeerHandlers: sendersession.PeerHandlerFactoryFunc(func(sendersession.PeerSession) (sendersession.PeerHandler, error) {
			return e2eNoopPeerHandler{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = factory.Stop(context.Background(), "test done") })

	shareURL, err := prepared.Capability().URL("https://front.example")
	if err != nil {
		t.Fatal(err)
	}

	var dialCount atomic.Int32
	eng, err := engine.New(engine.Config{
		Receive: engine.ReceiveDependencies{
			ReceiverDial: func(_ context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
				dialCount.Add(1)
				senderCh, receiverCh := newE2EFramePair()
				go func() {
					if _, admitErr := factory.AdmitChannel(ctx, senderCh); admitErr != nil {
						_ = senderCh.Close()
					}
				}()
				return &e2eReceiveConn{
					descriptor: prepared.Registration().Descriptor,
					channel:    receiverCh,
					done:       make(chan struct{}),
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	app := newApplication("preview-session", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           eng.Close,
		log:             func(string, any) {},
		openReceiveSession: func(ctx context.Context, req engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			s, openErr := eng.OpenReceiveSession(ctx, req)
			if openErr != nil {
				return nil, openErr
			}
			return &engineReceiveSessionAdapter{session: s}, nil
		},
	})
	srv, err := listen(app, "preview-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		srv.close()
		if closeErr := app.close(); closeErr != nil {
			t.Errorf("app.close: %v", closeErr)
		}
	}()

	conn, _, err := websocket.Dial(ctx, "ws://"+srv.address+"/control", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer preview-secret"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()

	readUntil := func(pred func(Snapshot) bool) Snapshot {
		t.Helper()
		for {
			var msg Message
			if readErr := wsjson.Read(ctx, conn, &msg); readErr != nil {
				t.Fatalf("wsjson.Read: %v", readErr)
			}
			if msg.Error != nil {
				t.Fatalf("unexpected error: %+v", msg.Error)
			}
			if msg.Snapshot != nil && pred(*msg.Snapshot) {
				return *msg.Snapshot
			}
		}
	}

	readUntil(func(s Snapshot) bool { return s.SessionID == "preview-session" })

	if err := wsjson.Write(ctx, conn, Request{
		ID:      "1",
		Command: "receive_open",
		Receive: &ReceiveInput{URL: shareURL, Connectivity: "relay-only"},
	}); err != nil {
		t.Fatal(err)
	}
	snap := readUntil(func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Entries) == 5
	})

	entries := make(map[string]ReceiveEntryView, 5)
	for _, e := range snap.ReceiveSession.Entries {
		entries[e.Name] = e
	}
	sid := snap.ReceiveSession.SessionID
	client := &http.Client{Timeout: 5 * time.Second}
	doPreview := func(query string, token string, origin string) *http.Response {
		t.Helper()
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+srv.address+"/receive/preview?"+query, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		return resp
	}

	// 1. Security checks: missing auth, wrong token, foreign Origin all return 401.
	photo := entries["photo.png"]
	photoQuery := fmt.Sprintf("session_id=%s&file_id=%s&expected_size=%d&mode=auto", sid, photo.NodeID, *photo.Size)
	for _, tc := range []struct {
		token  string
		origin string
	}{
		{"", ""},
		{"wrong", ""},
		{"preview-secret", "https://evil.example"},
	} {
		resp := doPreview(photoQuery, tc.token, tc.origin)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 for auth=%q origin=%q, got %d", tc.token, tc.origin, resp.StatusCode)
		}
	}

	// 2. Valid automatic photo preview streams exact PNG bytes and metadata headers.
	resp := doPreview(photoQuery, "preview-secret", "")
	gotPhoto, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK ||
		resp.Header.Get("Content-Type") != "image/png" ||
		resp.Header.Get("X-WindShare-Preview-Kind") != "image" ||
		resp.Header.Get("X-WindShare-Preview-Width") != "48" ||
		resp.Header.Get("X-WindShare-Preview-Height") != "32" ||
		!bytes.Equal(gotPhoto, photoBytes) {
		t.Fatalf("unexpected PNG preview response: status=%d headers=%v len=%d", resp.StatusCode, resp.Header, len(gotPhoto))
	}

	// 3. Revision size mismatch returns 409 preview_revision_changed.
	staleQuery := fmt.Sprintf("session_id=%s&file_id=%s&expected_size=%d&mode=manual", sid, photo.NodeID, *photo.Size+1)
	resp = doPreview(staleQuery, "preview-secret", "")
	var staleErr Failure
	_ = json.NewDecoder(resp.Body).Decode(&staleErr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || staleErr.Code != "preview_revision_changed" {
		t.Fatalf("expected 409 preview_revision_changed, got %d %+v", resp.StatusCode, staleErr)
	}

	// 4. Long Chinese UTF-8 log truncates cleanly to <= 256 KiB valid UTF-8.
	longLog := entries["long.log"]
	logQuery := fmt.Sprintf("session_id=%s&file_id=%s&expected_size=%d&mode=manual&allow_text=1", sid, longLog.NodeID, *longLog.Size)
	resp = doPreview(logQuery, "preview-secret", "")
	gotLog, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK ||
		resp.Header.Get("X-WindShare-Preview-Kind") != "text" ||
		resp.Header.Get("X-WindShare-Preview-Truncated") != "true" ||
		!utf8.Valid(gotLog) || len(gotLog) == 0 || len(gotLog) > 256*1024 {
		t.Fatalf("unexpected truncated text preview: status=%d truncated=%q validUTF8=%v len=%d",
			resp.StatusCode, resp.Header.Get("X-WindShare-Preview-Truncated"), utf8.Valid(gotLog), len(gotLog))
	}

	// 5. Binary file returns 415 preview_unsupported.
	bin := entries["app.bin"]
	resp = doPreview(fmt.Sprintf("session_id=%s&file_id=%s&mode=manual&allow_text=1", sid, bin.NodeID), "preview-secret", "")
	var binErr Failure
	_ = json.NewDecoder(resp.Body).Decode(&binErr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType || binErr.Code != "preview_unsupported" {
		t.Fatalf("expected 415 preview_unsupported, got %d %+v", resp.StatusCode, binErr)
	}

	// 6. Animated GIF frame bomb returns 413 preview_too_large.
	bomb := entries["bomb.gif"]
	resp = doPreview(fmt.Sprintf("session_id=%s&file_id=%s&mode=manual&allow_text=0", sid, bomb.NodeID), "preview-secret", "")
	var bombErr Failure
	_ = json.NewDecoder(resp.Body).Decode(&bombErr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || bombErr.Code != "preview_too_large" {
		t.Fatalf("expected 413 preview_too_large, got %d %+v", resp.StatusCode, bombErr)
	}

	// 7. Modifying a shared file on disk after catalog commit returns 409 preview_revision_changed.
	drifted := entries["drifted.txt"]
	if err := os.WriteFile(filepath.Join(sharedDir, "drifted.txt"), []byte("after modification with new size"), 0o600); err != nil {
		t.Fatal(err)
	}
	resp = doPreview(fmt.Sprintf("session_id=%s&file_id=%s&expected_size=%d&mode=manual&allow_text=1", sid, drifted.NodeID, *drifted.Size), "preview-secret", "")
	var driftErr Failure
	_ = json.NewDecoder(resp.Body).Decode(&driftErr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || driftErr.Code != "preview_revision_changed" {
		t.Fatalf("expected 409 preview_revision_changed for on-disk file drift, got %d %+v", resp.StatusCode, driftErr)
	}

	// 8. Zero extra relay dials across browse + all previews!
	if dialCount.Load() != 1 {
		t.Fatalf("expected single zero-rehandshake dial, got %d", dialCount.Load())
	}
}

func TestHostDesktopReceivePreviewCancelsOnServerClose(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	var fileID catalog.FileID
	rootID[0] = 0x71
	fileID[0] = 0x72
	entry, _ := catalog.NewFileEntry(fileID, "slow.png", 1024, catalog.ModifiedTime{})

	fake := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{entry}},
	})
	started := make(chan struct{})
	canceled := make(chan struct{})
	app := newApplication("cancel-session", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fake.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			fake.markConnected(rootID)
			return &blockingPreviewSession{fakeReceiveSession: fake, started: started, canceled: canceled}, nil
		},
		log: func(string, any) {},
	})
	srv, err := listen(app, "cancel-secret")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.close() }()

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded
	})

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/receive/preview?session_id=%s&file_id=%s",
			srv.address, snap.ReceiveSession.SessionID, encodeIdentity(fileID[:])), nil)
		req.Header.Set("Authorization", "Bearer cancel-secret")
		resp, reqErr := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if reqErr == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("preview handler did not start")
	}

	closeDone := make(chan struct{})
	go func() {
		srv.close()
		close(closeDone)
	}()

	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("server.close did not cancel in-flight preview context")
	}
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("server.close hung waiting for canceled preview worker")
	}
	<-reqDone
}

type blockingPreviewSession struct {
	*fakeReceiveSession
	started  chan struct{}
	canceled chan struct{}
}

func (b *blockingPreviewSession) StreamFilePreview(ctx context.Context, _ engine.FilePreviewRequest, _ func(engine.FilePreviewMeta) (io.Writer, error)) error {
	close(b.started)
	<-ctx.Done()
	close(b.canceled)
	return ctx.Err()
}
