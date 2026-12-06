package protocolsession

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"github.com/windshare/windshare/core/catalog"
)

const (
	// Cap the handshake root preload at 16 KiB plaintext so the combined
	// ServerHello frame fits well inside the relay's single-frame startup grant
	// and opaque frame ceiling without inflating handshake latency for huge roots.
	MaxHandshakeRootPreloadBytes           = 16 << 10
	HandshakeRootPreloadTagBytes           = EnvelopeTagBytes
	MaxHandshakeRootPreloadCiphertextBytes = MaxHandshakeRootPreloadBytes + HandshakeRootPreloadTagBytes

	handshakeRootCatalogLabel     = "windshare/v2 handshake/root-catalog"
	handshakeRootCatalogAADDomain = handshakeRootCatalogLabel + "\x00"
)

// PreloadedRootCatalog carries an optional size-bounded opaque root-preload
// payload exchanged during the v4 handshake (canonically a single-page
// synthetic-root CatalogPage authenticated outside protocolsession). Its zero
// value represents an absent preload.
type PreloadedRootCatalog struct {
	payload []byte
}

// ServerHelloPreloadError reports a post-signature root-preload framing or
// opt-in failure while preserving the authenticated handshake identity derived
// from ClientHello and the verified ServerHello header.
type ServerHelloPreloadError struct {
	cause           error
	sessionID       ProtocolSessionID
	initialLaneID   uint32
	ciphertextBytes uint32
	detail          string
}

func (e *ServerHelloPreloadError) Error() string {
	if e == nil {
		return ""
	}
	if e.detail != "" {
		return fmt.Sprintf("%v: %v: %s", ErrServerHelloMalformed, e.cause, e.detail)
	}
	return fmt.Sprintf("%v: %v", ErrServerHelloMalformed, e.cause)
}

func (e *ServerHelloPreloadError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{ErrServerHelloMalformed, e.cause}
}

func (e *ServerHelloPreloadError) ProtocolSessionID() ProtocolSessionID {
	if e == nil {
		return ProtocolSessionID{}
	}
	return e.sessionID
}

func (e *ServerHelloPreloadError) InitialLaneID() uint32 {
	if e == nil {
		return 0
	}
	return e.initialLaneID
}

func (e *ServerHelloPreloadError) InitialLaneEpoch() uint32 { return 0 }

func (e *ServerHelloPreloadError) CiphertextBytes() uint32 {
	if e == nil {
		return 0
	}
	return e.ciphertextBytes
}

// NewPreloadedRootCatalog validates that payload is non-empty and within
// MaxHandshakeRootPreloadBytes and returns a cloned opaque preload payload.
// Catalog CBOR and signature validation happens outside protocolsession.
func NewPreloadedRootCatalog(payload []byte) (PreloadedRootCatalog, error) {
	if len(payload) == 0 || len(payload) > MaxHandshakeRootPreloadBytes {
		return PreloadedRootCatalog{}, ErrHandshakeInput
	}
	return PreloadedRootCatalog{payload: append([]byte(nil), payload...)}, nil
}

func (p PreloadedRootCatalog) Present() bool { return len(p.payload) > 0 }
func (p PreloadedRootCatalog) Len() int      { return len(p.payload) }

func (p PreloadedRootCatalog) Bytes() []byte {
	if len(p.payload) == 0 {
		return nil
	}
	return append([]byte(nil), p.payload...)
}

func (p *PreloadedRootCatalog) Destroy() {
	if p == nil {
		return
	}
	clear(p.payload)
	p.payload = nil
}

// SealServerHello atomically signs ServerHello with the exact root-preload
// ciphertext length, derives session keys, and encrypts the optional single-page
// synthetic-root preload under a dedicated single-use key derived from the
// ephemeral handshake secret.
func SealServerHello(
	client ClientHello,
	senderNonce []byte,
	senderPrivate *ecdh.PrivateKey,
	initialLaneID uint32,
	senderSigningKey ed25519.PrivateKey,
	sessionAuthKey []byte,
	rootPreload PreloadedRootCatalog,
) (ServerHello, SessionKeys, error) {
	if !client.valid {
		return ServerHello{}, SessionKeys{}, ErrHandshakeInput
	}
	if !client.admitted {
		return ServerHello{}, SessionKeys{}, ErrClientHelloReplay
	}
	if len(rootPreload.payload) > MaxHandshakeRootPreloadBytes {
		return ServerHello{}, SessionKeys{}, ErrHandshakeInput
	}
	if rootPreload.Present() && !client.RequestsRootPreload() {
		return ServerHello{}, SessionKeys{}, ErrHandshakeInput
	}
	private, err := normalizeX25519Private(senderPrivate)
	if err != nil {
		return ServerHello{}, SessionKeys{}, err
	}
	var ciphertextLen uint32
	if rootPreload.Present() {
		ciphertextLen = uint32(len(rootPreload.payload) + HandshakeRootPreloadTagBytes)
	}
	hello, err := buildServerHello(client, senderNonce, private.PublicKey(), initialLaneID, ciphertextLen, senderSigningKey)
	if err != nil {
		return ServerHello{}, SessionKeys{}, err
	}
	keys, handshakeSecret, err := deriveSessionWithSecret(
		private, hello.senderPublic, client.receiverPublic, sessionAuthKey, client, hello,
	)
	if err != nil {
		return ServerHello{}, SessionKeys{}, err
	}
	defer clear(handshakeSecret)
	if !rootPreload.Present() {
		return hello, keys, nil
	}
	ciphertext, err := sealHandshakeRootPreload(handshakeSecret, client.share, keys.id, keys.transcriptHash, rootPreload.payload)
	if err != nil {
		keys.Destroy()
		return ServerHello{}, SessionKeys{}, err
	}
	hello.rootPreloadCiphertext = ciphertext
	return hello, keys, nil
}

func validRootPreloadCiphertextLength(length uint32) bool {
	return length == 0 || (length > HandshakeRootPreloadTagBytes && length <= MaxHandshakeRootPreloadCiphertextBytes)
}

func sealHandshakeRootPreload(
	handshakeSecret []byte,
	share catalog.ShareInstance,
	sessionID ProtocolSessionID,
	transcriptHash TranscriptHash,
	plaintext []byte,
) ([]byte, error) {
	aead, err := newHandshakeRootAEAD(handshakeSecret, transcriptHash)
	if err != nil {
		return nil, err
	}
	// A zero nonce is safe because rootCatalogKey is derived from ephemeral
	// X25519 + fresh per-handshake nonces (with ClientHello replay protection)
	// and encrypts at most one payload before being zeroed.
	var nonce [EnvelopeNonceBytes]byte
	ciphertextLen := uint32(len(plaintext) + aead.Overhead())
	aad := handshakeRootCatalogAAD(share, sessionID, ciphertextLen)
	return aead.Seal(nil, nonce[:], plaintext, aad), nil
}

func openHandshakeRootPreload(
	handshakeSecret []byte,
	share catalog.ShareInstance,
	sessionID ProtocolSessionID,
	transcriptHash TranscriptHash,
	ciphertext []byte,
) ([]byte, error) {
	if !validRootPreloadCiphertextLength(uint32(len(ciphertext))) || len(ciphertext) == 0 {
		return nil, ErrServerHelloPreloadAuth
	}
	aead, err := newHandshakeRootAEAD(handshakeSecret, transcriptHash)
	if err != nil {
		return nil, err
	}
	var nonce [EnvelopeNonceBytes]byte
	aad := handshakeRootCatalogAAD(share, sessionID, uint32(len(ciphertext)))
	plaintext, err := aead.Open(nil, nonce[:], ciphertext, aad)
	if err != nil {
		return nil, ErrServerHelloPreloadAuth
	}
	return plaintext, nil
}

func newHandshakeRootAEAD(handshakeSecret []byte, transcriptHash TranscriptHash) (cipher.AEAD, error) {
	rawKey, err := hkdf.Key(
		sha256.New,
		handshakeSecret,
		nil,
		string(domainInfo(handshakeRootCatalogLabel, transcriptHash[:])),
		TrafficKeyBytes,
	)
	if err != nil {
		return nil, fmt.Errorf("derive handshake root preload key: %w", err)
	}
	defer clear(rawKey)
	block, err := aes.NewCipher(rawKey)
	if err != nil {
		return nil, fmt.Errorf("create handshake root preload cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create handshake root preload GCM: %w", err)
	}
	return aead, nil
}

func handshakeRootCatalogAAD(
	share catalog.ShareInstance,
	sessionID ProtocolSessionID,
	ciphertextLength uint32,
) []byte {
	aad := make([]byte, 0, len(handshakeRootCatalogAADDomain)+1+catalog.IdentityBytes+IdentityBytes+4)
	aad = append(aad, handshakeRootCatalogAADDomain...)
	aad = append(aad, WireVersion)
	aad = append(aad, share.Bytes()...)
	aad = append(aad, sessionID[:]...)
	return binary.BigEndian.AppendUint32(aad, ciphertextLength)
}
