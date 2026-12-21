package relayv2

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/coder/websocket"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

const (
	registrationReadLimit         = v2.MaxDescriptorBytes + v2.DescriptorDeliveryHeaderBytes
	maxPostRegistrationFrameBytes = v2.OpaqueRouteHeaderBytes + v2.MaxOpaqueCiphertextBytes
)

type DialOptions struct {
	ownerReserveKey string
	HTTPClient      *http.Client
	Header          http.Header
	Heartbeat       HeartbeatConfig
	// ReceiveCapacity is shared by every session on this physical connection.
	// Zero selects the native default; partial declarations are invalid.
	ReceiveCapacity v2.ReceiveCapacity
	// LifecycleObservationCapacity enables a producer-owned bounded stream.
	// Zero disables lifecycle observation without allocating producer work.
	LifecycleObservationCapacity int
	// SocketDialer lets deterministic tests and embedded callers own the
	// transport boundary without weakening the protocol handshake.
	SocketDialer func(context.Context, string, http.Header) (BinarySocket, error)
	ObserveStage func(DialStage)
}

func (options DialOptions) dial(ctx context.Context, target, relayBaseURL string) (_ BinarySocket, failure error) {
	started := time.Now()
	if options.ObserveStage != nil {
		defer func() {
			options.ObserveStage(DialStage{Stage: DialStageWebSocket, Duration: time.Since(started), Failure: failure})
		}()
		ctx = traceDial(ctx, options.ObserveStage)
	}
	if options.SocketDialer != nil {
		socket, err := options.SocketDialer(ctx, target, options.Header.Clone())
		return socket, dialFailure(relayBaseURL, nil, err)
	}
	socket, err := options.upgrade(ctx, target, relayBaseURL)
	if err != nil {
		return nil, err
	}
	return &BufferedSocket{Conn: socket}, nil
}

func (options DialOptions) upgrade(ctx context.Context, target, relayBaseURL string) (*websocket.Conn, error) {
	// coder/websocket owns the handshake response body on every outcome, so
	// closing it here would violate the dialer's transport ownership contract.
	dial := func(opts DialOptions) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(ctx, target, &websocket.DialOptions{
			HTTPClient: opts.HTTPClient, HTTPHeader: opts.Header,
		})
	}
	socket, response, err := dial(options) //nolint:bodyclose
	if err != nil && options.ownerReserveKey != "" && offersOwnerReserve(response) {
		// The second upgrade shares the original deadline. No protocol frame
		// has been sent yet, so the share proof still runs exactly once.
		socket, response, err = dial(options.WithBearer(options.ownerReserveKey)) //nolint:bodyclose
	}
	if err != nil {
		return nil, dialFailure(relayBaseURL, response, err)
	}
	return socket, nil
}

type RegistrationStats struct {
	BytesSent     uint64
	BytesReceived uint64
}

type SenderConfig struct {
	RelayBaseURL     string
	Init             v2.RegisterInit
	SenderPrivateKey ed25519.PrivateKey
	Descriptor       []byte
	ResumeToken      v2.ResumeToken
	Dial             DialOptions
}

type SenderConnection struct {
	endpoint v2.RelayEndpoint
	link     *link
	stats    RegistrationStats
}

// RegistrationNotSentError proves this DialSender call failed before attempting
// any REGISTER/RESUME writes. Other failures may have left a remote registration.
// Wrappers that retry must retain uncertainty from every attempt, independently
// of whether dial observations are enabled.
type RegistrationNotSentError struct {
	Cause error
}

func (err *RegistrationNotSentError) Error() string {
	return "relay registration not sent: " + err.Cause.Error()
}

func (err *RegistrationNotSentError) Unwrap() error { return err.Cause }

func DialSender(ctx context.Context, config SenderConfig) (_ *SenderConnection, failure error) {
	capacity, err := normalizeReceiveCapacity(config.Dial.ReceiveCapacity)
	if err != nil {
		return nil, &RegistrationNotSentError{Cause: err}
	}
	config.Dial.ReceiveCapacity = capacity
	if config.Dial.LifecycleObservationCapacity < 0 {
		return nil, &RegistrationNotSentError{Cause: ErrLifecycleObservationCapacity}
	}
	if _, err := config.Dial.Heartbeat.Normalize(); err != nil {
		return nil, &RegistrationNotSentError{Cause: err}
	}
	endpoint, err := validateSenderRegistration(config)
	if err != nil {
		return nil, &RegistrationNotSentError{Cause: err}
	}
	socket, err := config.Dial.dial(ctx, endpoint.DialURL, config.RelayBaseURL)
	if err != nil {
		return nil, &RegistrationNotSentError{Cause: err}
	}
	socket.SetReadLimit(registrationReadLimit)
	admissionStarted := time.Now()
	if config.Dial.ObserveStage != nil {
		defer func() {
			config.Dial.ObserveStage(DialStage{Stage: "admission", Duration: time.Since(admissionStarted), Failure: failure})
		}()
	}
	stats := RegistrationStats{}
	fail := func(cause error) (*SenderConnection, error) {
		_ = socket.Close(websocket.StatusProtocolError, "")
		return nil, cause
	}
	init := v2.DeliveryRegisterInit{Registration: config.Init, ReceiveCapacity: capacity}
	initBytes, _ := init.MarshalBinary()
	if err := writeRegistration(ctx, socket, initBytes, &stats); err != nil {
		return fail(err)
	}
	if config.Init.Mode == v2.RegistrationResume {
		credential, marshalErr := (v2.ResumeCredential{Token: config.ResumeToken}).MarshalBinary()
		if marshalErr != nil {
			return fail(marshalErr)
		}
		if err := writeRegistration(ctx, socket, credential, &stats); err != nil {
			return fail(err)
		}
	}
	challengeBytes, err := readRegistration(ctx, socket, &stats)
	if err != nil {
		return fail(err)
	}
	if relayErr := parseRelayError(challengeBytes); relayErr != nil {
		return fail(relayErr)
	}
	challenge, err := v2.ParseChallenge(challengeBytes)
	if err != nil {
		return fail(ErrProtocol)
	}
	proof, err := v2.NewDeliveryRegisterProof(init, challenge, endpoint.Identity, config.SenderPrivateKey)
	if errors.Is(err, v2.ErrPurpose) {
		return fail(errors.Join(ErrProtocol, err))
	}
	if err != nil {
		return fail(err)
	}
	proofBytes, _ := proof.MarshalBinary()
	if err := writeRegistration(ctx, socket, proofBytes, &stats); err != nil {
		return fail(err)
	}
	if config.Init.Mode == v2.RegistrationFresh {
		upload, marshalErr := (v2.DescriptorUpload{Object: config.Descriptor}).MarshalBinary()
		if marshalErr != nil {
			return fail(marshalErr)
		}
		if err := writeRegistration(ctx, socket, upload, &stats); err != nil {
			return fail(err)
		}
	}
	ackBytes, err := readRegistration(ctx, socket, &stats)
	if err != nil {
		return fail(err)
	}
	if relayErr := parseRelayError(ackBytes); relayErr != nil {
		return fail(relayErr)
	}
	ack, err := v2.ParseRegistered(ackBytes)
	if err != nil || ack.ShareID != config.Init.ShareID || ack.ShareInstance != config.Init.ShareInstance ||
		ack.DescriptorDigest != config.Init.DescriptorDigest {
		return fail(ErrProtocol)
	}
	socket.SetReadLimit(maxPostRegistrationFrameBytes)
	link, err := newLink(context.Background(), socket, false, config.Dial)
	if err != nil {
		return fail(err)
	}
	link.start()
	return &SenderConnection{endpoint: endpoint, link: link, stats: stats}, nil
}

func validateSenderRegistration(config SenderConfig) (v2.RelayEndpoint, error) {
	endpoint, err := v2.RelayEndpointForShare(config.RelayBaseURL, config.Init.ShareID)
	if err != nil {
		// Local address conflicts cannot recover by retrying the same registration.
		return v2.RelayEndpoint{}, errors.Join(ErrProtocol, err)
	}
	if config.Init.Validate() != nil || len(config.SenderPrivateKey) != ed25519.PrivateKeySize ||
		config.Init.Mode == v2.RegistrationFresh && len(config.Descriptor) == 0 {
		return v2.RelayEndpoint{}, ErrProtocol
	}
	return endpoint, nil
}

func (connection *SenderConnection) Accept(ctx context.Context) (*Channel, error) {
	if connection == nil || connection.link == nil {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		// Pending retired channels are evicted atomically on retirement, so any
		// dequeued channel is open and transfers consumer ownership here.
		if channel := connection.link.dequeueAccepted(); channel != nil {
			return channel, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-connection.link.done:
			return nil, errors.Join(ErrClosed, connection.link.Err())
		case <-connection.link.acceptWake:
			if err := ctx.Err(); err != nil {
				// Relay the wake signal to sibling Accept callers when a concurrently
				// canceled caller consumes the single coalesced notification token.
				connection.link.wakeAcceptIfPending()
				return nil, err
			}
		}
	}
}

func (connection *SenderConnection) RegistrationStats() RegistrationStats { return connection.stats }
func (connection *SenderConnection) Endpoint() v2.RelayEndpoint           { return connection.endpoint }
func (connection *SenderConnection) Done() <-chan struct{}                { return connection.link.done }
func (connection *SenderConnection) Err() error                           { return connection.link.Err() }

// LifecycleTrace is nil when lifecycle observations were not enabled at dial.
func (connection *SenderConnection) LifecycleTrace() <-chan LifecycleTrace {
	if connection == nil || connection.link == nil {
		return nil
	}
	return connection.link.lifecycleTrace()
}

// CompleteObservations closes lifecycle stream admission and returns the
// producer-proven enqueue/loss cut owned by this relay connection.
func (connection *SenderConnection) CompleteObservations() LifecycleObservationCompletion {
	if connection == nil || connection.link == nil {
		return LifecycleObservationCompletion{}
	}
	return connection.link.completeObservations()
}
func (connection *SenderConnection) Close() error {
	if connection == nil || connection.link == nil {
		return nil
	}
	connection.link.stop(nil)
	return nil
}

type ReceiverConfig struct {
	RelayBaseURL string
	ShareID      v2.ShareID
	Dial         DialOptions
}

type ReceiverConnection struct {
	endpoint   v2.RelayEndpoint
	descriptor []byte
	channel    *Channel
	link       *link
}

func DialReceiver(ctx context.Context, config ReceiverConfig) (*ReceiverConnection, error) {
	capacity, err := normalizeReceiveCapacity(config.Dial.ReceiveCapacity)
	if err != nil {
		return nil, err
	}
	config.Dial.ReceiveCapacity = capacity
	if config.Dial.LifecycleObservationCapacity < 0 {
		return nil, ErrLifecycleObservationCapacity
	}
	if _, err := config.Dial.Heartbeat.Normalize(); err != nil {
		return nil, err
	}
	endpoint, err := v2.RelayEndpointForShare(config.RelayBaseURL, config.ShareID)
	if err != nil {
		return nil, errors.Join(ErrProtocol, err)
	}
	joinBytes, err := (v2.DeliveryJoin{ShareID: config.ShareID, ReceiveCapacity: capacity}).MarshalBinary()
	if err != nil {
		return nil, err
	}
	socket, err := config.Dial.dial(ctx, endpoint.DialURL, config.RelayBaseURL)
	if err != nil {
		return nil, err
	}
	fail := func(cause error) (*ReceiverConnection, error) {
		_ = socket.Close(websocket.StatusProtocolError, "")
		return nil, cause
	}
	socket.SetReadLimit(registrationReadLimit)
	if err := writeBinary(ctx, socket, joinBytes); err != nil {
		return fail(err)
	}
	response, err := readBinary(ctx, socket)
	if err != nil {
		return fail(err)
	}
	if relayErr := parseRelayError(response); relayErr != nil {
		return fail(relayErr)
	}
	delivery, err := v2.ParseDescriptorDelivery(response)
	if err != nil {
		return fail(ErrProtocol)
	}
	socket.SetReadLimit(maxPostRegistrationFrameBytes)
	link, err := newLink(context.Background(), socket, true, config.Dial)
	if err != nil {
		return fail(err)
	}
	channel := link.installFixed(delivery.RelaySessionID)
	if channel == nil {
		link.cancel()
		return fail(ErrProtocol)
	}
	link.start()
	return &ReceiverConnection{
		endpoint: endpoint, descriptor: delivery.Object, channel: channel, link: link,
	}, nil
}

func (connection *ReceiverConnection) Descriptor() []byte {
	return append([]byte(nil), connection.descriptor...)
}
func (connection *ReceiverConnection) Channel() *Channel          { return connection.channel }
func (connection *ReceiverConnection) Endpoint() v2.RelayEndpoint { return connection.endpoint }
func (connection *ReceiverConnection) Done() <-chan struct{}      { return connection.link.done }

// Err reports the failure of this fixed receiver route. It may become non-nil
// before Done closes once SettlementNotice retires the fixed session while
// SettlementAck is still draining. Routine post-retirement socket teardown
// (*SocketError) does not erase ErrSessionRetired, while non-socket link
// failures (such as ErrProtocol) still take precedence. A local Channel.Close()
// retires with nil cause and keeps Err nil unless the link later fails.
func (connection *ReceiverConnection) Err() error {
	if connection == nil {
		return nil
	}
	var linkErr, channelErr error
	if connection.link != nil {
		linkErr = connection.link.Err()
	}
	if connection.channel != nil {
		channelErr = connection.channel.Err()
	}
	if linkErr == nil {
		return channelErr
	}
	if errors.Is(channelErr, ErrSessionRetired) {
		if _, socketClosed := errors.AsType[*SocketError](linkErr); socketClosed {
			return channelErr
		}
	}
	return linkErr
}

// LifecycleTrace is nil when lifecycle observations were not enabled at dial.
func (connection *ReceiverConnection) LifecycleTrace() <-chan LifecycleTrace {
	if connection == nil || connection.link == nil {
		return nil
	}
	return connection.link.lifecycleTrace()
}

// CompleteObservations closes lifecycle stream admission and returns the
// producer-proven enqueue/loss cut owned by this relay connection.
func (connection *ReceiverConnection) CompleteObservations() LifecycleObservationCompletion {
	if connection == nil || connection.link == nil {
		return LifecycleObservationCompletion{}
	}
	return connection.link.completeObservations()
}
func (connection *ReceiverConnection) Close() error {
	if connection == nil || connection.link == nil {
		return nil
	}
	// A retired receive stream may still be draining accepted frames. Its
	// application owner releases that bounded remainder when leaving the link.
	if connection.channel != nil {
		_ = connection.channel.Close()
	}
	connection.link.stop(nil)
	return nil
}

type StopConfig struct {
	RelayBaseURL     string
	ShareID          v2.ShareID
	ShareInstance    v2.ShareInstance
	PKHash           v2.PKHash
	StopID           v2.StopID
	SenderPrivateKey ed25519.PrivateKey
	Dial             DialOptions
}

// StopResult describes a completed, signed STOP exchange.
type StopResult uint8

const (
	// StopRevoked confirms durable revocation of the current route. The relay
	// retains the receipt for 24 hours. Previously submitted bytes may arrive.
	StopRevoked StopResult = iota + 1
	// StopAbsent means the relay reported no route after proof submission.
	// No receipt was created and no revocation is confirmed.
	StopAbsent
)

// Stop signs a fresh challenge. After a lost reply, retry with the same StopID
// to recover the receipt within its retention period.
func Stop(ctx context.Context, config StopConfig) (result StopResult, err error) {
	endpoint, err := v2.RelayEndpointForShare(config.RelayBaseURL, config.ShareID)
	if err != nil {
		return 0, errors.Join(ErrProtocol, err)
	}
	init := v2.StopInit{
		ShareID: config.ShareID, ShareInstance: config.ShareInstance, PKHash: config.PKHash,
		RelayIdentity: endpoint.Identity, StopID: config.StopID,
	}
	initBytes, err := init.MarshalBinary()
	if err != nil || len(config.SenderPrivateKey) != ed25519.PrivateKeySize {
		return 0, ErrProtocol
	}
	socket, err := config.Dial.dial(ctx, endpoint.DialURL, config.RelayBaseURL)
	if err != nil {
		return 0, err
	}
	defer func() {
		// A matching STOPPED is durable. Waiting for a second acknowledgement
		// at the WebSocket layer would hold a slot needed by other withdrawals.
		if closer, ok := socket.(interface{ CloseNow() error }); ok && result == StopRevoked {
			_ = closer.CloseNow()
			return
		}
		_ = socket.Close(websocket.StatusNormalClosure, "")
	}()
	if err := writeBinary(ctx, socket, initBytes); err != nil {
		return 0, err
	}
	challengeBytes, err := readBinary(ctx, socket)
	if err != nil {
		return 0, err
	}
	if relayErr := parseRelayError(challengeBytes); relayErr != nil {
		if refusal, ok := errors.AsType[*RelayError](relayErr); ok && refusal.Code == v2.ErrorNotFound {
			return 0, ErrProtocol
		}
		return 0, relayErr
	}
	challenge, err := v2.ParseChallenge(challengeBytes)
	if err != nil || challenge.Purpose != v2.ChallengeStop {
		return 0, ErrProtocol
	}
	proof, err := v2.NewStopProof(init, challenge, config.SenderPrivateKey)
	if err != nil {
		return 0, err
	}
	proofBytes, _ := proof.MarshalBinary()
	if err := writeBinary(ctx, socket, proofBytes); err != nil {
		return 0, err
	}
	stoppedBytes, err := readBinary(ctx, socket)
	if err != nil {
		return 0, err
	}
	if relayErr := parseRelayError(stoppedBytes); relayErr != nil {
		if refusal, ok := errors.AsType[*RelayError](relayErr); ok && refusal.Code == v2.ErrorNotFound {
			return StopAbsent, nil
		}
		return 0, relayErr
	}
	stopped, err := v2.ParseStopped(stoppedBytes)
	if err != nil || stopped.StopID != config.StopID {
		return 0, ErrProtocol
	}
	return StopRevoked, nil
}

type RelayError struct {
	Code       v2.ErrorCode
	RetryAfter time.Duration
}

func (err *RelayError) Error() string {
	switch err.Code {
	case v2.ErrorAdmission:
		return "relay capacity temporarily exhausted"
	case v2.ErrorAccessDenied:
		return "relay access refused; enroll this device again or install a valid access key"
	case v2.ErrorAccessUnavailable:
		return "relay access service temporarily unavailable"
	}
	return fmt.Sprintf("relay v2 rejected request with code %d", err.Code)
}

func parseRelayError(encoded []byte) error {
	if len(encoded) < 4 || string(encoded[:4]) != "WS2E" {
		return nil
	}
	frame, err := v2.ParseError(encoded)
	if err != nil {
		return ErrProtocol
	}
	return &RelayError{Code: frame.Code, RetryAfter: frame.RetryAfter}
}

func writeRegistration(ctx context.Context, socket BinarySocket, encoded []byte, stats *RegistrationStats) error {
	if err := writeBinary(ctx, socket, encoded); err != nil {
		return err
	}
	stats.BytesSent += uint64(len(encoded))
	return nil
}

func readRegistration(ctx context.Context, socket BinarySocket, stats *RegistrationStats) ([]byte, error) {
	encoded, err := readBinary(ctx, socket)
	if err != nil {
		return nil, err
	}
	stats.BytesReceived += uint64(len(encoded))
	return encoded, nil
}

func NewFreshRegisterInit(
	shareID v2.ShareID,
	shareInstance v2.ShareInstance,
	pkHash v2.PKHash,
	descriptor []byte,
	resumeToken v2.ResumeToken,
) (v2.RegisterInit, error) {
	if len(descriptor) == 0 || len(descriptor) > v2.MaxDescriptorBytes {
		return v2.RegisterInit{}, ErrProtocol
	}
	return v2.RegisterInit{
		Mode: v2.RegistrationFresh, ShareID: shareID, ShareInstance: shareInstance, PKHash: pkHash,
		DescriptorDigest: sha256.Sum256(descriptor), ResumeTokenHash: sha256.Sum256(resumeToken[:]),
	}, nil
}

func ResumeInit(fresh v2.RegisterInit) (v2.RegisterInit, error) {
	if fresh.Mode != v2.RegistrationFresh || fresh.Validate() != nil {
		return v2.RegisterInit{}, ErrProtocol
	}
	fresh.Mode = v2.RegistrationResume
	return fresh, nil
}
