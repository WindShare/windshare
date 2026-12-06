package protocolsession

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/senderauth"
)

const (
	// The signed hello binds the online message contract independently of links.
	WireVersion           = byte(4)
	HandshakeNonceBytes   = 32
	X25519KeyBytes        = 32
	SessionAuthKeyBytes   = sha256.Size
	TrafficKeyBytes       = sha256.Size
	TranscriptHashBytes   = sha256.Size
	ClientHelloBodySize   = 4 + 1 + 1 + catalog.IdentityBytes + IdentityBytes + HandshakeNonceBytes + X25519KeyBytes
	ClientHelloSize       = ClientHelloBodySize + sha256.Size
	ServerHelloBodySize   = 4 + 1 + sha256.Size + HandshakeNonceBytes + X25519KeyBytes + 4 + 4 + 4
	ServerHelloHeaderSize = ServerHelloBodySize + ed25519.SignatureSize
	ClientHelloReplayTTL  = 5 * time.Minute
)

// ClientHelloFlags advertises receiver-requested handshake options in ClientHello.
// Unknown bits are rejected fail-closed so future flags cannot be silently ignored.
type ClientHelloFlags uint8

const (
	ClientHelloFlagsNone              ClientHelloFlags = 0
	ClientHelloFlagRequestRootPreload ClientHelloFlags = 1 << 0
	clientHelloKnownFlags                              = ClientHelloFlagRequestRootPreload
)

func (f ClientHelloFlags) Valid() bool               { return f&^clientHelloKnownFlags == 0 }
func (f ClientHelloFlags) RequestsRootPreload() bool { return f&ClientHelloFlagRequestRootPreload != 0 }

const (
	clientHelloMagic             = "WS2C"
	serverHelloMagic             = "WS2S"
	clientHelloDomain            = "windshare/v2 client-hello\x00"
	serverHelloDomain            = "windshare/v2 server-hello\x00"
	protocolSessionDomain        = "windshare/v2 protocol-session\x00"
	handshakeDomain              = "windshare/v2 handshake"
	receiverToSenderTrafficLabel = "windshare/v2 traffic/receiver-to-sender"
	senderToReceiverTrafficLabel = "windshare/v2 traffic/sender-to-receiver"
)

var (
	ErrHandshakeInput                = errors.New("protocol session handshake input is invalid")
	ErrClientHelloMalformed          = errors.New("protocol session client hello is malformed")
	ErrClientHelloProof              = errors.New("protocol session client hello proof is invalid")
	ErrClientHelloReplay             = errors.New("protocol session client hello was already admitted")
	ErrClientHelloReplayBudget       = errors.New("protocol session client hello replay budget is exhausted")
	ErrServerHelloMalformed          = errors.New("protocol session server hello is malformed")
	ErrServerHelloUnsolicitedPreload = errors.New("protocol session server hello carried unsolicited root preload")
	ErrServerHelloPreloadLength      = errors.New("protocol session server hello root preload length is invalid")
	ErrServerHelloSignature          = errors.New("protocol session server hello signature is invalid")
	ErrServerHelloPreloadAuth        = errors.New("protocol session server hello root preload authentication failed")
	ErrUnexpectedShare               = errors.New("protocol session hello belongs to another share")
	ErrUnsupportedVersion            = errors.New("protocol session wire version is unsupported")
	ErrKeyLength                     = errors.New("protocol session key must be exactly 32 bytes")
	ErrTrafficKeyDirection           = errors.New("protocol session traffic key has the wrong direction")
	ErrKeyAgreement                  = errors.New("protocol session X25519 key agreement failed")
)

type TranscriptHash [TranscriptHashBytes]byte

func (h TranscriptHash) Bytes() []byte { return append([]byte(nil), h[:]...) }
func (h TranscriptHash) Equal(other TranscriptHash) bool {
	return subtle.ConstantTimeCompare(h[:], other[:]) == 1
}

// TrafficKey carries its derivation direction so the two transcript keys cannot
// be interchanged at a lane boundary. Direction in envelope AAD detects a peer
// mismatch, but rejecting the mistake locally avoids emitting an undecryptable
// first frame and consuming the lane sequence.
type TrafficKey struct {
	value     [TrafficKeyBytes]byte
	direction Direction
	valid     bool
}

func TrafficKeyFromBytes(raw []byte, direction Direction) (TrafficKey, error) {
	var key TrafficKey
	if len(raw) != TrafficKeyBytes {
		return key, fmt.Errorf("%w: got %d", ErrKeyLength, len(raw))
	}
	if !direction.valid() {
		return key, ErrTrafficKeyDirection
	}
	copy(key.value[:], raw)
	key.direction = direction
	key.valid = true
	return key, nil
}

func (k TrafficKey) Bytes() []byte { return append([]byte(nil), k.value[:]...) }
func (k TrafficKey) Equal(other TrafficKey) bool {
	return k.valid == other.valid && k.direction == other.direction &&
		subtle.ConstantTimeCompare(k.value[:], other.value[:]) == 1
}
func (k *TrafficKey) Destroy() {
	if k != nil {
		clear(k.value[:])
		k.direction = 0
		k.valid = false
	}
}

type ClientHello struct {
	encoded        [ClientHelloSize]byte
	flags          ClientHelloFlags
	share          catalog.ShareInstance
	receiver       ReceiverInstanceID
	receiverNonce  [HandshakeNonceBytes]byte
	receiverPublic *ecdh.PublicKey
	valid          bool
	admitted       bool
}

// ClientHelloReplayGuard owns the atomic admission tombstone. ReceiverInstanceID
// is intentionally excluded because it is diagnostic and must not let a holder
// of the share capability replay the same nonce and ephemeral key.
type ClientHelloReplayGuard struct {
	mu sync.Mutex

	now        func() time.Time
	capacity   int
	tombstones map[[sha256.Size]byte]time.Time
}

func NewClientHelloReplayGuard(capacity int, now func() time.Time) (*ClientHelloReplayGuard, error) {
	if capacity <= 0 {
		return nil, ErrClientHelloReplayBudget
	}
	if now == nil {
		now = time.Now
	}
	return &ClientHelloReplayGuard{
		now: now, capacity: capacity, tombstones: make(map[[sha256.Size]byte]time.Time),
	}, nil
}

func (g *ClientHelloReplayGuard) admit(client ClientHello) error {
	if g == nil || !client.valid {
		return ErrHandshakeInput
	}
	fingerprint := client.replayFingerprint()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.now == nil {
		g.now = time.Now
	}
	if g.tombstones == nil {
		g.tombstones = make(map[[sha256.Size]byte]time.Time)
	}
	now := g.now()
	for candidate, expiresAt := range g.tombstones {
		if !now.Before(expiresAt) {
			delete(g.tombstones, candidate)
		}
	}
	if expiresAt, found := g.tombstones[fingerprint]; found && now.Before(expiresAt) {
		return ErrClientHelloReplay
	}
	if len(g.tombstones) >= g.capacity {
		return ErrClientHelloReplayBudget
	}
	g.tombstones[fingerprint] = now.Add(ClientHelloReplayTTL)
	return nil
}

// AcceptClientHello makes proof verification and replay admission one atomic
// sender-side API. Keeping the parser private prevents a future caller from
// admitting catalog work after authenticating a hello but forgetting its
// share-scoped replay tombstone.
func (g *ClientHelloReplayGuard) AcceptClientHello(
	encoded []byte,
	expectedShare catalog.ShareInstance,
	sessionAuthKey []byte,
) (ClientHello, error) {
	client, err := parseClientHello(encoded, expectedShare, sessionAuthKey)
	if err != nil {
		return ClientHello{}, err
	}
	if err := g.admit(client); err != nil {
		return ClientHello{}, err
	}
	client.admitted = true
	return client, nil
}

func (h ClientHello) replayFingerprint() [sha256.Size]byte {
	preimage := make([]byte, 0, catalog.IdentityBytes+HandshakeNonceBytes+X25519KeyBytes)
	preimage = append(preimage, h.share.Bytes()...)
	preimage = append(preimage, h.receiverNonce[:]...)
	preimage = append(preimage, h.receiverPublic.Bytes()...)
	return sha256.Sum256(preimage)
}

func NewClientHello(
	share catalog.ShareInstance,
	receiver ReceiverInstanceID,
	receiverNonce []byte,
	receiverPublic *ecdh.PublicKey,
	sessionAuthKey []byte,
	flags ClientHelloFlags,
) (ClientHello, error) {
	if share.IsZero() || receiver.IsZero() || len(receiverNonce) != HandshakeNonceBytes || !flags.Valid() {
		return ClientHello{}, ErrHandshakeInput
	}
	public, err := normalizeX25519Public(receiverPublic)
	if err != nil {
		return ClientHello{}, err
	}
	if err := validateSessionAuthKey(sessionAuthKey); err != nil {
		return ClientHello{}, err
	}

	body := make([]byte, 0, ClientHelloBodySize)
	body = append(body, clientHelloMagic...)
	body = append(body, WireVersion)
	body = append(body, byte(flags))
	body = append(body, share.Bytes()...)
	body = append(body, receiver[:]...)
	body = append(body, receiverNonce...)
	body = append(body, public.Bytes()...)
	proof := clientProof(sessionAuthKey, body)

	var hello ClientHello
	copy(hello.encoded[:ClientHelloBodySize], body)
	copy(hello.encoded[ClientHelloBodySize:], proof)
	hello.flags = flags
	hello.share = share
	hello.receiver = receiver
	copy(hello.receiverNonce[:], receiverNonce)
	hello.receiverPublic = public
	hello.valid = true
	return hello, nil
}

func parseClientHello(encoded []byte, expectedShare catalog.ShareInstance, sessionAuthKey []byte) (ClientHello, error) {
	if len(encoded) < len(clientHelloMagic)+1 {
		return ClientHello{}, fmt.Errorf("%w: got %d bytes", ErrClientHelloMalformed, len(encoded))
	}
	if string(encoded[:len(clientHelloMagic)]) != clientHelloMagic {
		return ClientHello{}, ErrClientHelloMalformed
	}
	// Check wire version before full body width so peers on older ClientHello
	// layouts fail cleanly with ErrUnsupportedVersion.
	if encoded[len(clientHelloMagic)] != WireVersion {
		return ClientHello{}, ErrUnsupportedVersion
	}
	if len(encoded) != ClientHelloSize {
		return ClientHello{}, fmt.Errorf("%w: got %d bytes", ErrClientHelloMalformed, len(encoded))
	}
	if expectedShare.IsZero() {
		return ClientHello{}, ErrHandshakeInput
	}
	if err := validateSessionAuthKey(sessionAuthKey); err != nil {
		return ClientHello{}, err
	}

	flagsOffset := len(clientHelloMagic) + 1
	shareOffset := flagsOffset + 1
	share, err := catalog.ShareInstanceFromBytes(encoded[shareOffset : shareOffset+catalog.IdentityBytes])
	if err != nil {
		return ClientHello{}, fmt.Errorf("%w: %w", ErrClientHelloMalformed, err)
	}
	if !share.Equal(expectedShare) {
		return ClientHello{}, ErrUnexpectedShare
	}
	// Authenticate the ClientHello body before inspecting flags or inner fields so
	// tampered frames fail with ErrClientHelloProof rather than ErrClientHelloMalformed.
	body := encoded[:ClientHelloBodySize]
	if !hmac.Equal(clientProof(sessionAuthKey, body), encoded[ClientHelloBodySize:]) {
		return ClientHello{}, ErrClientHelloProof
	}

	flags := ClientHelloFlags(encoded[flagsOffset])
	if !flags.Valid() {
		return ClientHello{}, ErrClientHelloMalformed
	}
	receiverOffset := shareOffset + catalog.IdentityBytes
	receiver, err := ReceiverInstanceIDFromBytes(encoded[receiverOffset : receiverOffset+IdentityBytes])
	if err != nil || receiver.IsZero() {
		return ClientHello{}, ErrClientHelloMalformed
	}
	nonceOffset := receiverOffset + IdentityBytes
	publicOffset := nonceOffset + HandshakeNonceBytes
	public, err := normalizeX25519PublicBytes(encoded[publicOffset:ClientHelloBodySize])
	if err != nil {
		return ClientHello{}, fmt.Errorf("%w: %w", ErrClientHelloMalformed, err)
	}

	var hello ClientHello
	copy(hello.encoded[:], encoded)
	hello.flags = flags
	hello.share = share
	hello.receiver = receiver
	copy(hello.receiverNonce[:], encoded[nonceOffset:publicOffset])
	hello.receiverPublic = public
	hello.valid = true
	return hello, nil
}

func (h ClientHello) Encoded() []byte                        { return append([]byte(nil), h.encoded[:]...) }
func (h ClientHello) Body() []byte                           { return append([]byte(nil), h.encoded[:ClientHelloBodySize]...) }
func (h ClientHello) Flags() ClientHelloFlags                { return h.flags }
func (h ClientHello) RequestsRootPreload() bool              { return h.flags.RequestsRootPreload() }
func (h ClientHello) ShareInstance() catalog.ShareInstance   { return h.share }
func (h ClientHello) ReceiverInstanceID() ReceiverInstanceID { return h.receiver }
func (h ClientHello) ReceiverNonce() []byte                  { return append([]byte(nil), h.receiverNonce[:]...) }
func (h ClientHello) ReceiverPublicKey() *ecdh.PublicKey     { return h.receiverPublic }

type ServerHello struct {
	encoded               [ServerHelloHeaderSize]byte
	rootPreloadCiphertext []byte
	clientDigest          [sha256.Size]byte
	transcriptHash        TranscriptHash
	protocolSessionID     ProtocolSessionID
	senderNonce           [HandshakeNonceBytes]byte
	senderPublic          *ecdh.PublicKey
	initialLaneID         uint32
	valid                 bool
}

func buildServerHello(
	client ClientHello,
	senderNonce []byte,
	senderPublic *ecdh.PublicKey,
	initialLaneID uint32,
	rootPreloadCiphertextLen uint32,
	senderSigningKey ed25519.PrivateKey,
) (ServerHello, error) {
	if !client.valid || !client.admitted || len(senderNonce) != HandshakeNonceBytes ||
		initialLaneID == 0 || len(senderSigningKey) != ed25519.PrivateKeySize ||
		!validRootPreloadCiphertextLength(rootPreloadCiphertextLen) {
		return ServerHello{}, ErrHandshakeInput
	}
	public, err := normalizeX25519Public(senderPublic)
	if err != nil {
		return ServerHello{}, err
	}
	clientDigest := sha256.Sum256(client.encoded[:])
	body := make([]byte, 0, ServerHelloBodySize)
	body = append(body, serverHelloMagic...)
	body = append(body, WireVersion)
	body = append(body, clientDigest[:]...)
	body = append(body, senderNonce...)
	body = append(body, public.Bytes()...)
	body = binary.BigEndian.AppendUint32(body, initialLaneID)
	body = binary.BigEndian.AppendUint32(body, 0)
	body = binary.BigEndian.AppendUint32(body, rootPreloadCiphertextLen)
	digest := sha256.Sum256(body)
	signature := ed25519.Sign(senderSigningKey, append([]byte(serverHelloDomain), digest[:]...))

	var hello ServerHello
	copy(hello.encoded[:ServerHelloBodySize], body)
	copy(hello.encoded[ServerHelloBodySize:], signature)
	hello.clientDigest = clientDigest
	hello.transcriptHash, hello.protocolSessionID = deriveTranscriptIdentity(client.encoded, hello.encoded)
	copy(hello.senderNonce[:], senderNonce)
	hello.senderPublic = public
	hello.initialLaneID = initialLaneID
	hello.valid = true
	return hello, nil
}

func ParseServerHello(encoded []byte, client ClientHello, sender *senderauth.Verifier) (ServerHello, error) {
	if !client.valid || !sender.Valid() {
		return ServerHello{}, ErrHandshakeInput
	}
	if len(encoded) < len(serverHelloMagic)+1 {
		return ServerHello{}, fmt.Errorf("%w: got %d bytes", ErrServerHelloMalformed, len(encoded))
	}
	if string(encoded[:len(serverHelloMagic)]) != serverHelloMagic {
		return ServerHello{}, ErrServerHelloMalformed
	}
	// Check wire version before the full header length so peers on older fixed-size
	// ServerHello formats fail cleanly with ErrUnsupportedVersion.
	if encoded[len(serverHelloMagic)] != WireVersion {
		return ServerHello{}, ErrUnsupportedVersion
	}
	if len(encoded) < ServerHelloHeaderSize {
		return ServerHello{}, fmt.Errorf("%w: got %d bytes", ErrServerHelloMalformed, len(encoded))
	}

	clientDigestOffset := len(serverHelloMagic) + 1
	clientDigest := sha256.Sum256(client.encoded[:])
	if subtle.ConstantTimeCompare(encoded[clientDigestOffset:clientDigestOffset+sha256.Size], clientDigest[:]) != 1 {
		return ServerHello{}, ErrServerHelloMalformed
	}

	// Authenticate the fixed signed header before evaluating sender-signed preload
	// framing or opt-in policy so tampered headers fail with ErrServerHelloSignature
	// and genuine preload rejections carry authenticated session correlation.
	body := encoded[:ServerHelloBodySize]
	bodyDigest := sha256.Sum256(body)
	preimage := append([]byte(serverHelloDomain), bodyDigest[:]...)
	if !sender.Verify(preimage, encoded[ServerHelloBodySize:ServerHelloHeaderSize]) {
		return ServerHello{}, ErrServerHelloSignature
	}

	nonceOffset := clientDigestOffset + sha256.Size
	publicOffset := nonceOffset + HandshakeNonceBytes
	laneOffset := publicOffset + X25519KeyBytes
	preloadLenOffset := laneOffset + 8
	public, err := normalizeX25519PublicBytes(encoded[publicOffset:laneOffset])
	if err != nil {
		return ServerHello{}, fmt.Errorf("%w: %w", ErrServerHelloMalformed, err)
	}
	laneID := binary.BigEndian.Uint32(encoded[laneOffset : laneOffset+4])
	laneEpoch := binary.BigEndian.Uint32(encoded[laneOffset+4 : preloadLenOffset])
	if laneID == 0 || laneEpoch != 0 {
		return ServerHello{}, ErrServerHelloMalformed
	}

	var signedHeader [ServerHelloHeaderSize]byte
	copy(signedHeader[:], encoded[:ServerHelloHeaderSize])
	transcriptHash, protocolSessionID := deriveTranscriptIdentity(client.encoded, signedHeader)

	rootPreloadLen := binary.BigEndian.Uint32(encoded[preloadLenOffset:ServerHelloBodySize])
	// Validate preload framing before opt-in policy so malformed or truncated
	// lengths classify identically across Go and Web before checking request flags.
	if !validRootPreloadCiphertextLength(rootPreloadLen) ||
		uint64(len(encoded)) != uint64(ServerHelloHeaderSize)+uint64(rootPreloadLen) {
		return ServerHello{}, &ServerHelloPreloadError{
			cause:         ErrServerHelloPreloadLength,
			sessionID:     protocolSessionID,
			initialLaneID: laneID,
			detail:        fmt.Sprintf("got %d bytes", len(encoded)),
		}
	}
	if rootPreloadLen > 0 && !client.RequestsRootPreload() {
		return ServerHello{}, &ServerHelloPreloadError{
			cause:           ErrServerHelloUnsolicitedPreload,
			sessionID:       protocolSessionID,
			initialLaneID:   laneID,
			ciphertextBytes: rootPreloadLen,
		}
	}

	hello := ServerHello{
		encoded:           signedHeader,
		clientDigest:      clientDigest,
		transcriptHash:    transcriptHash,
		protocolSessionID: protocolSessionID,
		senderPublic:      public,
		initialLaneID:     laneID,
		valid:             true,
	}
	if rootPreloadLen > 0 {
		hello.rootPreloadCiphertext = append([]byte(nil), encoded[ServerHelloHeaderSize:]...)
	}
	copy(hello.senderNonce[:], encoded[nonceOffset:publicOffset])
	return hello, nil
}

func (h ServerHello) Encoded() []byte {
	encoded := make([]byte, 0, ServerHelloHeaderSize+len(h.rootPreloadCiphertext))
	encoded = append(encoded, h.encoded[:]...)
	return append(encoded, h.rootPreloadCiphertext...)
}

func (h ServerHello) SignedHeader() []byte             { return append([]byte(nil), h.encoded[:]...) }
func (h ServerHello) Body() []byte                     { return append([]byte(nil), h.encoded[:ServerHelloBodySize]...) }
func (h ServerHello) SenderNonce() []byte              { return append([]byte(nil), h.senderNonce[:]...) }
func (h ServerHello) SenderPublicKey() *ecdh.PublicKey { return h.senderPublic }

// ProtocolSessionID returns the authenticated session identity bound to the
// verified ClientHello and signed ServerHello header, so callers can correlate
// post-signature failures even when session key derivation fails closed.
func (h ServerHello) ProtocolSessionID() ProtocolSessionID { return h.protocolSessionID }
func (h ServerHello) InitialLaneID() uint32                { return h.initialLaneID }
func (h ServerHello) InitialLaneEpoch() uint32             { return 0 }
func (h ServerHello) HasRootPreload() bool                 { return len(h.rootPreloadCiphertext) > 0 }
func (h ServerHello) RootPreloadCiphertextLen() uint32     { return uint32(len(h.rootPreloadCiphertext)) }
func (h ServerHello) RootPreloadCiphertext() []byte {
	if len(h.rootPreloadCiphertext) == 0 {
		return nil
	}
	return append([]byte(nil), h.rootPreloadCiphertext...)
}

type SessionKeys struct {
	id               ProtocolSessionID
	transcriptHash   TranscriptHash
	receiverToSender TrafficKey
	senderToReceiver TrafficKey
}

func DeriveReceiverSession(
	receiverPrivate *ecdh.PrivateKey,
	sessionAuthKey []byte,
	client ClientHello,
	server ServerHello,
) (SessionKeys, PreloadedRootCatalog, error) {
	if server.HasRootPreload() && !client.RequestsRootPreload() {
		return SessionKeys{}, PreloadedRootCatalog{}, ErrHandshakeInput
	}
	keys, handshakeSecret, err := deriveSessionWithSecret(
		receiverPrivate, client.receiverPublic, server.senderPublic, sessionAuthKey, client, server,
	)
	if err != nil {
		return SessionKeys{}, PreloadedRootCatalog{}, err
	}
	defer clear(handshakeSecret)
	if !server.HasRootPreload() {
		return keys, PreloadedRootCatalog{}, nil
	}
	plaintext, err := openHandshakeRootPreload(
		handshakeSecret, client.share, keys.id, keys.transcriptHash, server.rootPreloadCiphertext,
	)
	if err != nil {
		keys.Destroy()
		return SessionKeys{}, PreloadedRootCatalog{}, err
	}
	return keys, PreloadedRootCatalog{payload: plaintext}, nil
}

func (k SessionKeys) ProtocolSessionID() ProtocolSessionID { return k.id }
func (k SessionKeys) TranscriptHash() TranscriptHash       { return k.transcriptHash }
func (k SessionKeys) ReceiverToSender() TrafficKey         { return k.receiverToSender }
func (k SessionKeys) SenderToReceiver() TrafficKey         { return k.senderToReceiver }
func (k *SessionKeys) Destroy() {
	if k == nil {
		return
	}
	k.receiverToSender.Destroy()
	k.senderToReceiver.Destroy()
}

func deriveSessionWithSecret(
	localPrivate *ecdh.PrivateKey,
	expectedLocalPublic *ecdh.PublicKey,
	peerPublic *ecdh.PublicKey,
	sessionAuthKey []byte,
	client ClientHello,
	server ServerHello,
) (SessionKeys, []byte, error) {
	if !client.valid || !server.valid {
		return SessionKeys{}, nil, ErrHandshakeInput
	}
	clientDigest := sha256.Sum256(client.encoded[:])
	if subtle.ConstantTimeCompare(clientDigest[:], server.clientDigest[:]) != 1 {
		return SessionKeys{}, nil, ErrHandshakeInput
	}
	if err := validateSessionAuthKey(sessionAuthKey); err != nil {
		return SessionKeys{}, nil, err
	}
	private, err := normalizeX25519Private(localPrivate)
	if err != nil {
		return SessionKeys{}, nil, err
	}
	localPublic := private.PublicKey().Bytes()
	if expectedLocalPublic == nil || subtle.ConstantTimeCompare(localPublic, expectedLocalPublic.Bytes()) != 1 {
		return SessionKeys{}, nil, ErrKeyAgreement
	}
	peer, err := normalizeX25519Public(peerPublic)
	if err != nil {
		return SessionKeys{}, nil, err
	}
	shared, err := private.ECDH(peer)
	if err != nil {
		return SessionKeys{}, nil, fmt.Errorf("%w: %w", ErrKeyAgreement, err)
	}
	defer clear(shared)

	transcriptHash := server.transcriptHash
	sessionID := server.protocolSessionID

	handshakeInfo := domainInfo(handshakeDomain, transcriptHash[:])
	handshakeSecret, err := hkdf.Key(sha256.New, shared, sessionAuthKey, string(handshakeInfo), SessionAuthKeyBytes)
	if err != nil {
		return SessionKeys{}, nil, fmt.Errorf("derive handshake secret: %w", err)
	}
	receiverToSender, err := deriveTrafficKey(
		handshakeSecret,
		receiverToSenderTrafficLabel,
		transcriptHash[:],
		DirectionReceiverToSender,
	)
	if err != nil {
		clear(handshakeSecret)
		return SessionKeys{}, nil, err
	}
	senderToReceiver, err := deriveTrafficKey(
		handshakeSecret,
		senderToReceiverTrafficLabel,
		transcriptHash[:],
		DirectionSenderToReceiver,
	)
	if err != nil {
		clear(handshakeSecret)
		receiverToSender.Destroy()
		return SessionKeys{}, nil, err
	}
	return SessionKeys{
		id: sessionID, transcriptHash: transcriptHash,
		receiverToSender: receiverToSender, senderToReceiver: senderToReceiver,
	}, handshakeSecret, nil
}

func deriveTranscriptIdentity(
	clientEncoded [ClientHelloSize]byte,
	serverEncoded [ServerHelloHeaderSize]byte,
) (TranscriptHash, ProtocolSessionID) {
	var transcriptInput [ClientHelloSize + ServerHelloHeaderSize]byte
	copy(transcriptInput[:ClientHelloSize], clientEncoded[:])
	copy(transcriptInput[ClientHelloSize:], serverEncoded[:])
	transcriptHash := TranscriptHash(sha256.Sum256(transcriptInput[:]))

	var sessionPreimage [len(protocolSessionDomain) + sha256.Size]byte
	copy(sessionPreimage[:], protocolSessionDomain)
	copy(sessionPreimage[len(protocolSessionDomain):], transcriptHash[:])
	sessionDigest := sha256.Sum256(sessionPreimage[:])
	var sessionID ProtocolSessionID
	copy(sessionID[:], sessionDigest[:IdentityBytes])
	return transcriptHash, sessionID
}

func deriveTrafficKey(secret []byte, label string, context []byte, direction Direction) (TrafficKey, error) {
	raw, err := hkdf.Key(sha256.New, secret, nil, string(domainInfo(label, context)), TrafficKeyBytes)
	if err != nil {
		return TrafficKey{}, fmt.Errorf("derive traffic key: %w", err)
	}
	defer clear(raw)
	var key TrafficKey
	copy(key.value[:], raw)
	key.direction = direction
	key.valid = true
	return key, nil
}

func domainInfo(domain string, context []byte) []byte {
	info := make([]byte, 0, len(domain)+1+len(context))
	info = append(info, domain...)
	info = append(info, 0)
	return append(info, context...)
}

func clientProof(sessionAuthKey, body []byte) []byte {
	digest := sha256.Sum256(body)
	mac := hmac.New(sha256.New, sessionAuthKey)
	_, _ = mac.Write([]byte(clientHelloDomain))
	_, _ = mac.Write(digest[:])
	return mac.Sum(nil)
}

func validateSessionAuthKey(key []byte) error {
	if len(key) != SessionAuthKeyBytes {
		return fmt.Errorf("%w: got %d", ErrKeyLength, len(key))
	}
	return nil
}

func normalizeX25519Public(public *ecdh.PublicKey) (*ecdh.PublicKey, error) {
	if public == nil {
		return nil, ErrHandshakeInput
	}
	return normalizeX25519PublicBytes(public.Bytes())
}

func normalizeX25519PublicBytes(raw []byte) (*ecdh.PublicKey, error) {
	if len(raw) != X25519KeyBytes {
		return nil, ErrHandshakeInput
	}
	public, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrHandshakeInput, err)
	}
	return public, nil
}

func normalizeX25519Private(private *ecdh.PrivateKey) (*ecdh.PrivateKey, error) {
	if private == nil || len(private.Bytes()) != X25519KeyBytes {
		return nil, ErrHandshakeInput
	}
	normalized, err := ecdh.X25519().NewPrivateKey(private.Bytes())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrHandshakeInput, err)
	}
	return normalized, nil
}
