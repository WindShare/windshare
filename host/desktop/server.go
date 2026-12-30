package desktop

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/windshare/windshare/engine"
)

const (
	maximumClients            = 8
	maximumConcurrentPreview  = 4
	maximumMessageBytes       = 256 * 1024
	refreshInterval           = 5 * time.Second
	writeTimeout              = 2 * time.Second
	previewPayloadSizeHeader  = "X-WindShare-Preview-Payload-Size"
	previewErrorTrailerHeader = "X-WindShare-Preview-Error"
	maxPreviewTrailerHexBytes = 8 * 1024
)

type server struct {
	app          *Application
	token        string
	address      string
	ctx          context.Context
	cancel       context.CancelFunc
	previewSlots chan struct{}
	http         *http.Server
	listener     net.Listener
	mu           sync.Mutex
	connections  map[*websocket.Conn]struct{}
	closing      bool
	workers      sync.WaitGroup
	done         chan struct{}
}

func listen(app *Application, token string) (*server, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &server{
		app:          app,
		token:        token,
		address:      listener.Addr().String(),
		ctx:          ctx,
		cancel:       cancel,
		previewSlots: make(chan struct{}, maximumConcurrentPreview),
		listener:     listener,
		connections:  make(map[*websocket.Conn]struct{}),
		done:         make(chan struct{}),
	}
	s.http = &http.Server{
		Handler:           http.HandlerFunc(s.serve),
		ReadHeaderTimeout: writeTimeout,
		BaseContext:       func(net.Listener) context.Context { return s.ctx },
	}
	go func() {
		defer close(s.done)
		if err := s.http.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			app.deps.log("host.listener_failed", errorText(err))
		}
	}()
	return s, nil
}

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	// Native clients use an Authorization header. Browser-origin requests and
	// alternate Host values are rejected on every route, including loopback DNS rebinding.
	if r.Method != http.MethodGet || r.Host != s.address || r.Header.Get("Origin") != "" ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.token)) != 1 {
		http.Error(w, "unauthorized local control request", http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/control":
		if r.URL.RawQuery != "" {
			http.Error(w, "unauthorized local control request", http.StatusUnauthorized)
			return
		}
		s.serveControl(w, r)
	case "/receive/preview":
		s.serveReceivePreview(w, r)
	default:
		http.Error(w, "unauthorized local control request", http.StatusUnauthorized)
	}
}

func (s *server) serveControl(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closing || len(s.connections) >= maximumClients {
		s.mu.Unlock()
		http.Error(w, "host unavailable", http.StatusServiceUnavailable)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.mu.Unlock()
		return
	}
	s.connections[conn] = struct{}{}
	s.workers.Add(1)
	s.mu.Unlock()
	defer func() {
		_ = conn.CloseNow()
		s.mu.Lock()
		delete(s.connections, conn)
		s.mu.Unlock()
		s.workers.Done()
	}()
	s.control(conn)
}

func (s *server) serveReceivePreview(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		writePreviewError(w, http.StatusServiceUnavailable, failure("preview_session_unavailable", engine.ErrClosed))
		return
	}
	s.workers.Add(1)
	s.mu.Unlock()
	defer s.workers.Done()

	select {
	case s.previewSlots <- struct{}{}:
		defer func() { <-s.previewSlots }()
	case <-r.Context().Done():
		return
	}

	req, sessionID, err := parsePreviewRequest(r)
	if err != nil {
		writePreviewError(w, http.StatusBadRequest, failure("invalid_preview_request", err))
		return
	}
	handle, stageCtx, err := s.app.resolveReceivePreviewSession(sessionID)
	if err != nil {
		if errors.Is(err, engine.ErrPreviewRevisionChanged) {
			status, payload := classifyPreviewHTTPError(err)
			writePreviewError(w, status, payload)
			return
		}
		writePreviewError(w, http.StatusConflict, failure("preview_session_unavailable", err))
		return
	}

	previewCtx, cancelPreview := context.WithCancel(r.Context())
	defer cancelPreview()
	stopOnStageDetach := context.AfterFunc(stageCtx, cancelPreview)
	defer stopOnStageDetach()

	var (
		headersSent  bool
		expectedBody uint64
		writtenBody  uint64
		resolvedMeta engine.FilePreviewMeta
	)
	streamErr := handle.StreamFilePreview(previewCtx, req, func(meta engine.FilePreviewMeta) (io.Writer, error) {
		headersSent = true
		expectedBody = meta.PayloadSize
		resolvedMeta = meta
		headers := w.Header()
		headers.Set("Content-Type", meta.MIMEType)
		headers.Set("Cache-Control", "no-store")
		// Omit Content-Length and declare an error trailer so HTTP/1.1 streams
		// chunked without doubling image memory while preserving structured
		// mid-stream failures (e.g., multi-file revision drift or link loss).
		headers.Set("Trailer", previewErrorTrailerHeader)
		headers.Set(previewPayloadSizeHeader, strconv.FormatUint(meta.PayloadSize, 10))
		headers.Set("X-WindShare-Preview-Kind", string(meta.Kind))
		headers.Set("X-WindShare-Preview-File-Size", strconv.FormatUint(meta.FileSize, 10))
		if meta.Kind == engine.FilePreviewImage {
			headers.Set("X-WindShare-Preview-Width", strconv.FormatUint(uint64(meta.Width), 10))
			headers.Set("X-WindShare-Preview-Height", strconv.FormatUint(uint64(meta.Height), 10))
		} else {
			headers.Set("X-WindShare-Preview-Truncated", strconv.FormatBool(meta.Truncated))
		}
		w.WriteHeader(http.StatusOK)
		return &countingWriter{w: w, written: &writtenBody}, nil
	})
	if streamErr != nil {
		s.writeReceivePreviewFailure(w, r, stageCtx, sessionID, req, headersSent, writtenBody, expectedBody, streamErr)
		return
	}
	s.app.deps.log("host.receive_preview_completed", map[string]any{
		"session_id":    sessionID,
		"mode":          string(req.Mode),
		"kind":          string(resolvedMeta.Kind),
		"mime_type":     resolvedMeta.MIMEType,
		"payload_bytes": resolvedMeta.PayloadSize,
		"truncated":     resolvedMeta.Truncated,
	})
}

type countingWriter struct {
	w       io.Writer
	written *uint64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		*c.written += uint64(n)
	}
	return n, err
}

func parsePreviewRequest(r *http.Request) (engine.FilePreviewRequest, string, error) {
	q := r.URL.Query()
	sessionID := strings.TrimSpace(q.Get("session_id"))
	if sessionID == "" {
		return engine.FilePreviewRequest{}, "", errors.New("session_id is required")
	}
	fileID, err := decodeFileID(q.Get("file_id"))
	if err != nil {
		return engine.FilePreviewRequest{}, "", err
	}
	var expectedSize *uint64
	if rawSize := strings.TrimSpace(q.Get("expected_size")); rawSize != "" {
		parsed, parseErr := strconv.ParseUint(rawSize, 10, 64)
		if parseErr != nil {
			return engine.FilePreviewRequest{}, "", errors.New("invalid expected_size")
		}
		expectedSize = &parsed
	}
	var mode engine.FilePreviewMode
	switch strings.TrimSpace(q.Get("mode")) {
	case "", "manual":
		mode = engine.FilePreviewManual
	case "auto":
		mode = engine.FilePreviewAutoPhoto
	default:
		return engine.FilePreviewRequest{}, "", errors.New("unsupported preview mode")
	}
	allowText := mode == engine.FilePreviewManual
	if rawText := strings.TrimSpace(q.Get("allow_text")); rawText != "" {
		switch rawText {
		case "1", "true":
			allowText = true
		case "0", "false":
			allowText = false
		default:
			return engine.FilePreviewRequest{}, "", errors.New("invalid allow_text")
		}
	}
	return engine.FilePreviewRequest{
		FileID:       fileID,
		ExpectedSize: expectedSize,
		Mode:         mode,
		AllowText:    allowText,
	}, sessionID, nil
}

func isPreviewSourceChanged(err error, payload *Failure) bool {
	return errors.Is(err, engine.ErrPreviewRevisionChanged) ||
		(payload != nil && payload.EngineCode == string(engine.FailureSourceChanged))
}

func classifyPreviewHTTPError(err error) (int, *Failure) {
	switch {
	// Source drift takes precedence over speculative auto-deferral so HTTP
	// classification never disagrees with isPreviewSourceChanged / host locking.
	case errors.Is(err, engine.ErrPreviewRevisionChanged):
		return http.StatusConflict, failure("preview_revision_changed", err)
	case errors.Is(err, engine.ErrPreviewAutoDeferred):
		return http.StatusConflict, failure("preview_deferred", err)
	case errors.Is(err, engine.ErrPreviewTooLarge):
		return http.StatusRequestEntityTooLarge, failure("preview_too_large", err)
	case errors.Is(err, engine.ErrPreviewUnsupported):
		return http.StatusUnsupportedMediaType, failure("preview_unsupported", err)
	case errors.Is(err, engine.ErrPreviewCorrupt):
		return http.StatusUnprocessableEntity, failure("preview_corrupt", err)
	case errors.Is(err, engine.ErrClosed):
		return http.StatusServiceUnavailable, failure("preview_session_unavailable", err)
	default:
		return http.StatusBadGateway, engineFailure("preview_failed", err)
	}
}

func (s *server) writeReceivePreviewFailure(
	w http.ResponseWriter,
	r *http.Request,
	stageCtx context.Context,
	sessionID string,
	req engine.FilePreviewRequest,
	headersSent bool,
	writtenBody uint64,
	expectedBody uint64,
	streamErr error,
) {
	classifiedErr := streamErr
	if r.Context().Err() == nil && stageCtx.Err() != nil && errors.Is(streamErr, context.Canceled) {
		classifiedErr = engine.ErrClosed
	}
	status, payload := classifyPreviewHTTPError(classifiedErr)
	if isPreviewSourceChanged(classifiedErr, payload) {
		s.app.recordReceivePreviewSourceChanged(sessionID, req.FileID, req.ExpectedSize)
	}
	if !errors.Is(streamErr, context.Canceled) && r.Context().Err() == nil {
		s.app.deps.log("host.receive_preview_failed", map[string]any{
			"session_id":     sessionID,
			"mode":           string(req.Mode),
			"headers_sent":   headersSent,
			"written_bytes":  writtenBody,
			"expected_bytes": expectedBody,
			"error_code":     payload.Code,
			"engine_code":    payload.EngineCode,
			"error":          payload.Message,
		})
	}
	if !headersSent {
		writePreviewError(w, status, payload)
		return
	}
	if encoded, encErr := encodePreviewErrorTrailer(payload); encErr == nil {
		w.Header().Set(previewErrorTrailerHeader, encoded)
		return
	}
	if writtenBody < expectedBody {
		panic(http.ErrAbortHandler)
	}
}

func writePreviewError(w http.ResponseWriter, status int, payload *Failure) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, payload.Message, status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func encodePreviewErrorTrailer(payload *Failure) (string, error) {
	if payload == nil {
		payload = failure("preview_failed", errors.New("preview stream failed"))
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if len(body)*2 > maxPreviewTrailerHexBytes {
		slim := &Failure{
			Code:               payload.Code,
			EngineCode:         payload.EngineCode,
			DestinationBinding: payload.DestinationBinding,
			RetryAfterMs:       payload.RetryAfterMs,
		}
		body, err = json.Marshal(slim)
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(body), nil
}

func readRequests(ctx context.Context, conn *websocket.Conn, requests chan<- Request) {
	defer close(requests)
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if kind != websocket.MessageText {
			return
		}
		var request Request
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			return
		}
		var trailing any
		if decoder.Decode(&trailing) != io.EOF || len(request.ID) == 0 || len(request.ID) > 128 {
			return
		}
		select {
		case requests <- request:
		case <-ctx.Done():
			return
		}
	}
}

// These replies belong to the requesting settings page. Publishing them in
// snapshots would make every transfer update carry historical setup records.
func (a *Application) relayRecoveryReply(ctx context.Context, request Request) Message {
	reply := Message{Version: ProtocolVersion, ID: request.ID}
	if request.Command == "retry_relay_revocations" {
		if err := a.deps.retryRelayRevocations(ctx, request.Revocations); err != nil {
			reply.Error = setupFailure(err)
		}
	} else {
		recovery, err := a.deps.relayRecovery()
		if err != nil {
			reply.Error = failure("relay_recovery_unavailable", err)
		} else {
			reply.RelayRecovery = &recovery
		}
	}
	a.logRequestResult(request, reply.Error)
	return reply
}

func (s *server) control(conn *websocket.Conn) {
	ctx, cancel := context.WithCancel(context.Background())
	conn.SetReadLimit(maximumMessageBytes)
	requests := make(chan Request)
	// Bound outstanding reads and retries per client. Waiting on a relay must
	// never stall the control socket, even while another setup is running.
	const recoveryLimit = 4
	recoveryReplies := make(chan Message, recoveryLimit)
	recoveryPending := 0
	readerDone := make(chan struct{})
	go func() { defer close(readerDone); readRequests(ctx, conn, requests) }()
	defer func() { cancel(); _ = conn.CloseNow(); <-readerDone }()
	notifications, unsubscribe := s.app.subscribe()
	defer unsubscribe()
	timer := time.NewTimer(refreshInterval)
	timer.Stop()
	defer timer.Stop()
	var fallback <-chan time.Time
	snapshot := s.app.snapshot()
	if !writeMessage(ctx, conn, Message{Version: ProtocolVersion, Snapshot: &snapshot}) {
		return
	}
	for {
		if snapshot.active() && fallback == nil {
			timer.Reset(refreshInterval)
			fallback = timer.C
		} else if !snapshot.active() && fallback != nil {
			timer.Stop()
			fallback = nil
		}
		var message Message
		select {
		case request, ok := <-requests:
			if !ok {
				return
			}
			switch request.Command {
			case "relay_recovery", "retry_relay_revocations":
				if recoveryPending >= recoveryLimit {
					message = Message{Version: ProtocolVersion, ID: request.ID, Error: &Failure{Code: "relay_recovery_busy"}}
					break
				}
				recoveryPending++
				s.workers.Go(func() {
					recoveryReplies <- s.app.relayRecoveryReply(ctx, request)
				})
				continue
			case "set_account_view":
				message = s.app.setAccountView(notifications, request)
			default:
				message = s.app.execute(request)
			}
		case message = <-recoveryReplies:
			recoveryPending--
		case next := <-notifications.snapshots:
			if next.Revision <= snapshot.Revision {
				continue
			}
			message = Message{Version: ProtocolVersion, Snapshot: &next}
		case <-fallback:
			fallback = nil
			next := s.app.snapshot()
			if next.Revision <= snapshot.Revision {
				continue
			}
			message = Message{Version: ProtocolVersion, Snapshot: &next}
		}
		if message.Snapshot != nil {
			snapshot = *message.Snapshot
		}
		if !writeMessage(ctx, conn, message) {
			return
		}
	}
}

func writeMessage(ctx context.Context, conn *websocket.Conn, message Message) bool {
	data, err := message.bytes()
	if err != nil {
		return false
	}
	writeContext, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return conn.Write(writeContext, websocket.MessageText, data) == nil
}

func (s *server) close() {
	s.mu.Lock()
	s.closing = true
	s.cancel()
	for conn := range s.connections {
		_ = conn.CloseNow()
	}
	s.mu.Unlock()
	_ = s.http.Close()
	<-s.done
	s.workers.Wait()
}
