package protocolsession

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"
)

func TestSealServerHelloWithRootPreloadRoundTripAndAdversarialEdges(t *testing.T) {
	share := mustShare(t, sequentialBytes(0x41, IdentityBytes))
	receiver := mustReceiver(t, sequentialBytes(0xc1, IdentityBytes))
	receiverPrivate := newX25519Private(t, sequentialBytes(0x11, X25519KeyBytes))
	senderPrivate := newX25519Private(t, sequentialBytes(0x51, X25519KeyBytes))
	authKey := sequentialBytes(0xa1, SessionAuthKeyBytes)
	signingKey := ed25519.NewKeyFromSeed(sequentialBytes(0x21, ed25519.SeedSize))
	verifier := checkedSender(t, signingKey.Public().(ed25519.PublicKey))
	senderNonce := sequentialBytes(0x71, HandshakeNonceBytes)

	client, err := NewClientHello(share, receiver, sequentialBytes(0x81, HandshakeNonceBytes), receiverPrivate.PublicKey(), authKey, ClientHelloFlagRequestRootPreload)
	if err != nil {
		t.Fatalf("build client hello: %v", err)
	}
	admitted := admitBuiltClient(t, client, share, authKey)

	preloadBytes := sequentialBytes(0x30, 128)
	preload, err := NewPreloadedRootCatalog(preloadBytes)
	if err != nil {
		t.Fatalf("build preloaded root: %v", err)
	}
	server, senderKeys, err := SealServerHello(admitted, senderNonce, senderPrivate, 3, signingKey, authKey, preload)
	if err != nil {
		t.Fatalf("seal server hello with preload: %v", err)
	}
	defer senderKeys.Destroy()

	if !server.HasRootPreload() {
		t.Fatal("sealed server hello did not retain root preload")
	}
	if len(server.Encoded()) != ServerHelloHeaderSize+len(preloadBytes)+HandshakeRootPreloadTagBytes {
		t.Fatalf("encoded length = %d, want %d", len(server.Encoded()), ServerHelloHeaderSize+len(preloadBytes)+HandshakeRootPreloadTagBytes)
	}

	parsed, err := ParseServerHello(server.Encoded(), client, verifier)
	if err != nil {
		t.Fatalf("parse server hello with preload: %v", err)
	}
	if !parsed.HasRootPreload() || !bytes.Equal(parsed.RootPreloadCiphertext(), server.RootPreloadCiphertext()) {
		t.Fatal("parsed server hello did not preserve root preload ciphertext")
	}
	receiverKeys, openedPreload, err := DeriveReceiverSession(receiverPrivate, authKey, client, parsed)
	if err != nil {
		t.Fatalf("derive receiver session with preload: %v", err)
	}
	defer receiverKeys.Destroy()

	assertBytes(t, "root preload", openedPreload.Bytes(), preloadBytes)
	if !receiverKeys.ProtocolSessionID().Equal(senderKeys.ProtocolSessionID()) ||
		!receiverKeys.TranscriptHash().Equal(senderKeys.TranscriptHash()) ||
		!receiverKeys.ReceiverToSender().Equal(senderKeys.ReceiverToSender()) ||
		!receiverKeys.SenderToReceiver().Equal(senderKeys.SenderToReceiver()) {
		t.Fatal("sender and receiver derived different session keys with root preload")
	}

	// Tampering with ciphertext must fail closed and destroy derived traffic keys
	// while still exposing the authenticated session identity on the parsed header.
	tampered := server.Encoded()
	tampered[len(tampered)-1] ^= 0x01
	parsedTampered, err := ParseServerHello(tampered, client, verifier)
	if err != nil {
		t.Fatalf("parse tampered ciphertext frame: %v", err)
	}
	if !parsedTampered.ProtocolSessionID().Equal(senderKeys.ProtocolSessionID()) {
		t.Fatal("parsed tampered ServerHello session identity differs from sender")
	}
	badKeys, badPreload, err := DeriveReceiverSession(receiverPrivate, authKey, client, parsedTampered)
	if !errors.Is(err, ErrServerHelloPreloadAuth) || badPreload.Present() {
		t.Fatalf("tampered preload = (%v, %v), want ErrServerHelloPreloadAuth", badPreload.Present(), err)
	}
	if !badKeys.ProtocolSessionID().IsZero() || !badKeys.ReceiverToSender().Equal(TrafficKey{}) || !badKeys.SenderToReceiver().Equal(TrafficKey{}) {
		t.Fatal("failed preload auth returned non-zero SessionKeys")
	}

	// Unsolicited preload must be rejected both at sender sealing time and receiver parsing time.
	noPreloadClient, err := NewClientHello(share, receiver, sequentialBytes(0x82, HandshakeNonceBytes), receiverPrivate.PublicKey(), authKey, ClientHelloFlagsNone)
	if err != nil {
		t.Fatalf("build opt-out client hello: %v", err)
	}
	admittedNoPreload := admitBuiltClient(t, noPreloadClient, share, authKey)
	if _, _, err := SealServerHello(admittedNoPreload, senderNonce, senderPrivate, 3, signingKey, authKey, preload); !errors.Is(err, ErrHandshakeInput) {
		t.Fatalf("SealServerHello accepted unsolicited preload: %v", err)
	}
	unsolicitedLen := uint32(len(preloadBytes) + HandshakeRootPreloadTagBytes)
	unsolicitedHeader, err := buildServerHello(admittedNoPreload, senderNonce, senderPrivate.PublicKey(), 3, unsolicitedLen, signingKey)
	if err != nil {
		t.Fatalf("build unsolicited header: %v", err)
	}
	unsolicitedFrame := append(unsolicitedHeader.SignedHeader(), make([]byte, unsolicitedLen)...)
	_, err = ParseServerHello(unsolicitedFrame, noPreloadClient, verifier)
	preloadErr, ok := errors.AsType[*ServerHelloPreloadError](err)
	if !errors.Is(err, ErrServerHelloMalformed) || !errors.Is(err, ErrServerHelloUnsolicitedPreload) || !ok ||
		!preloadErr.ProtocolSessionID().Equal(unsolicitedHeader.ProtocolSessionID()) ||
		preloadErr.InitialLaneID() != 3 || preloadErr.InitialLaneEpoch() != 0 ||
		preloadErr.CiphertextBytes() != unsolicitedLen {
		t.Fatalf("ParseServerHello unsolicited = (%v, %+v), want correlated ErrServerHelloUnsolicitedPreload", err, preloadErr)
	}
	// Truncated unsolicited preload must classify as invalid framing length before
	// opt-in policy while still exposing authenticated session correlation.
	_, err = ParseServerHello(unsolicitedHeader.SignedHeader(), noPreloadClient, verifier)
	preloadErr, ok = errors.AsType[*ServerHelloPreloadError](err)
	if !errors.Is(err, ErrServerHelloPreloadLength) || errors.Is(err, ErrServerHelloUnsolicitedPreload) || !ok ||
		!preloadErr.ProtocolSessionID().Equal(unsolicitedHeader.ProtocolSessionID()) ||
		preloadErr.InitialLaneID() != 3 || preloadErr.CiphertextBytes() != 0 {
		t.Fatalf("truncated unsolicited preload = (%v, %+v), want correlated ErrServerHelloPreloadLength", err, preloadErr)
	}
	// Tampering with rootPreloadLen before signature verification (with or without
	// matching garbage bytes) must report ErrServerHelloSignature rather than
	// attributing a preload failure to the sender.
	cleanNoPreload, _, err := SealServerHello(admittedNoPreload, senderNonce, senderPrivate, 3, signingKey, authKey, PreloadedRootCatalog{})
	if err != nil {
		t.Fatalf("seal clean no-preload server hello: %v", err)
	}
	tamperedUnsolicited := append(cleanNoPreload.SignedHeader(), make([]byte, unsolicitedLen)...)
	binary.BigEndian.PutUint32(tamperedUnsolicited[ServerHelloBodySize-4:ServerHelloBodySize], unsolicitedLen)
	if _, err := ParseServerHello(tamperedUnsolicited, noPreloadClient, verifier); !errors.Is(err, ErrServerHelloSignature) || errors.Is(err, ErrServerHelloUnsolicitedPreload) || errors.Is(err, ErrServerHelloPreloadLength) {
		t.Fatalf("tampered unsolicited preload = %v, want ErrServerHelloSignature", err)
	}
	tamperedLengthOnly := cleanNoPreload.SignedHeader()
	binary.BigEndian.PutUint32(tamperedLengthOnly[ServerHelloBodySize-4:ServerHelloBodySize], unsolicitedLen)
	if _, err := ParseServerHello(tamperedLengthOnly, noPreloadClient, verifier); !errors.Is(err, ErrServerHelloSignature) || errors.Is(err, ErrServerHelloPreloadLength) {
		t.Fatalf("tampered preload length header = %v, want ErrServerHelloSignature", err)
	}
	// Invalid lane identity on a signed header must reject as plain malformed
	// before preload classification so diagnostics never emit lane_id=0.
	badLane := append([]byte(nil), unsolicitedFrame...)
	binary.BigEndian.PutUint32(badLane[ServerHelloBodySize-12:ServerHelloBodySize-8], 0)
	badLaneDigest := sha256.Sum256(badLane[:ServerHelloBodySize])
	copy(badLane[ServerHelloBodySize:ServerHelloHeaderSize], ed25519.Sign(signingKey, append([]byte(serverHelloDomain), badLaneDigest[:]...)))
	if _, err := ParseServerHello(badLane, noPreloadClient, verifier); !errors.Is(err, ErrServerHelloMalformed) || errors.Is(err, ErrServerHelloUnsolicitedPreload) || errors.Is(err, ErrServerHelloPreloadLength) {
		t.Fatalf("signed zero-lane unsolicited preload = %v, want plain ErrServerHelloMalformed", err)
	}
	if _, err := ParseServerHello(server.Encoded(), noPreloadClient, verifier); !errors.Is(err, ErrServerHelloMalformed) || errors.Is(err, ErrServerHelloUnsolicitedPreload) || errors.Is(err, ErrServerHelloPreloadLength) {
		t.Fatalf("mismatched ClientHello with preload = %v, want plain ErrServerHelloMalformed", err)
	}

	// Stripping ciphertext or appending trailing bytes must fail framing validation.
	if _, err := ParseServerHello(server.SignedHeader(), client, verifier); !errors.Is(err, ErrServerHelloMalformed) {
		t.Fatalf("stripped preload ciphertext: got %v", err)
	}
	if _, err := ParseServerHello(append(server.Encoded(), 0x00), client, verifier); !errors.Is(err, ErrServerHelloMalformed) {
		t.Fatalf("trailing byte after preload ciphertext: got %v", err)
	}

	// A peer still speaking v3 fixed 173-byte ServerHello must fail with ErrUnsupportedVersion.
	legacyV3 := make([]byte, 173)
	copy(legacyV3, serverHelloMagic)
	legacyV3[len(serverHelloMagic)] = 3
	if _, err := ParseServerHello(legacyV3, client, verifier); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("legacy v3 frame: got %v, want ErrUnsupportedVersion", err)
	}

	// Reject impossible signed rootPreloadCiphertextLength values (1..16 and > max).
	for _, invalidLen := range []uint32{1, HandshakeRootPreloadTagBytes, MaxHandshakeRootPreloadCiphertextBytes + 1} {
		raw := make([]byte, ServerHelloHeaderSize+int(invalidLen))
		copy(raw[:ServerHelloBodySize], server.Body())
		binary.BigEndian.PutUint32(raw[ServerHelloBodySize-4:ServerHelloBodySize], invalidLen)
		digest := sha256.Sum256(raw[:ServerHelloBodySize])
		sig := ed25519.Sign(signingKey, append([]byte(serverHelloDomain), digest[:]...))
		copy(raw[ServerHelloBodySize:ServerHelloHeaderSize], sig)
		if _, err := ParseServerHello(raw, client, verifier); !errors.Is(err, ErrServerHelloMalformed) {
			t.Fatalf("invalid preload length %d: got %v, want ErrServerHelloMalformed", invalidLen, err)
		}
	}

	// Reject empty/oversized preload construction and unadmitted client at sealing time.
	if _, err := NewPreloadedRootCatalog(nil); !errors.Is(err, ErrHandshakeInput) {
		t.Fatalf("empty preload constructor: got %v", err)
	}
	if _, err := NewPreloadedRootCatalog(make([]byte, MaxHandshakeRootPreloadBytes+1)); !errors.Is(err, ErrHandshakeInput) {
		t.Fatalf("oversized preload constructor: got %v", err)
	}
	if _, _, err := SealServerHello(client, senderNonce, senderPrivate, 3, signingKey, authKey, preload); !errors.Is(err, ErrClientHelloReplay) {
		t.Fatalf("unadmitted client: got %v", err)
	}

	// Exact 16 KiB boundary succeeds, and zero PreloadedRootCatalog seals as absent (177B).
	maxPreloadBytes := bytes.Repeat([]byte{0x5a}, MaxHandshakeRootPreloadBytes)
	maxPreload, err := NewPreloadedRootCatalog(maxPreloadBytes)
	if err != nil {
		t.Fatalf("build max preload: %v", err)
	}
	maxServer, maxSenderKeys, err := SealServerHello(admitted, senderNonce, senderPrivate, 3, signingKey, authKey, maxPreload)
	if err != nil {
		t.Fatalf("seal max preload: %v", err)
	}
	defer maxSenderKeys.Destroy()
	parsedMax, err := ParseServerHello(maxServer.Encoded(), client, verifier)
	if err != nil {
		t.Fatalf("parse max preload: %v", err)
	}
	maxReceiverKeys, openedMax, err := DeriveReceiverSession(receiverPrivate, authKey, client, parsedMax)
	if err != nil {
		t.Fatalf("open max preload: %v", err)
	}
	defer maxReceiverKeys.Destroy()
	gotMax := openedMax.Bytes()
	assertBytes(t, "max root preload", gotMax, maxPreloadBytes)
	// PreloadedRootCatalog is an immutable value; mutating returned bytes must not alter it.
	gotMax[0] ^= 0xff
	assertBytes(t, "max root preload immutable", openedMax.Bytes(), maxPreloadBytes)

	noPreloadServer, noPreloadKeys, err := SealServerHello(admitted, senderNonce, senderPrivate, 3, signingKey, authKey, PreloadedRootCatalog{})
	if err != nil {
		t.Fatalf("seal empty preload: %v", err)
	}
	defer noPreloadKeys.Destroy()
	if noPreloadServer.HasRootPreload() || len(noPreloadServer.Encoded()) != ServerHelloHeaderSize {
		t.Fatalf("empty preload server hello: hasPreload=%v len=%d", noPreloadServer.HasRootPreload(), len(noPreloadServer.Encoded()))
	}
}

type rootPreloadTranscriptVector struct {
	Name                     string `json:"name"`
	ClientHelloB64           string `json:"clientHelloB64"`
	HandshakeSecretB64       string `json:"handshakeSecretB64"`
	InitialLaneEpoch         uint32 `json:"initialLaneEpoch"`
	InitialLaneID            uint32 `json:"initialLaneId"`
	ProtocolSessionIDB64     string `json:"protocolSessionIdB64"`
	ReceiverPrivateB64       string `json:"receiverPrivateB64"`
	ReceiverToSenderKeyB64   string `json:"receiverToSenderKeyB64"`
	RootPreloadAADB64        string `json:"rootPreloadAadB64"`
	RootPreloadCiphertextB64 string `json:"rootPreloadCiphertextB64"`
	RootPreloadKeyB64        string `json:"rootPreloadKeyB64"`
	RootPreloadPlaintextB64  string `json:"rootPreloadPlaintextB64"`
	SenderPrivateB64         string `json:"senderPrivateB64"`
	SenderToReceiverKeyB64   string `json:"senderToReceiverKeyB64"`
	ServerBodyB64            string `json:"serverBodyB64"`
	ServerHelloFrameB64      string `json:"serverHelloFrameB64"`
	ServerHelloHeaderB64     string `json:"serverHelloHeaderB64"`
	ServerSignatureB64       string `json:"serverSignatureB64"`
	SessionAuthKeyB64        string `json:"sessionAuthKeyB64"`
	TranscriptHashB64        string `json:"transcriptHashB64"`
}

func TestRootPreloadTranscriptMatchesGoldenSessionVector(t *testing.T) {
	var vector rootPreloadTranscriptVector
	decodeSessionCase(t, "sender-authenticated-x25519-transcript-with-root-preload", &vector)

	clientEncoded := decodeB64(t, vector.ClientHelloB64)
	sessionAuthKey := decodeB64(t, vector.SessionAuthKeyB64)
	share := mustShare(t, clientEncoded[6:6+16])
	replayGuard, err := NewClientHelloReplayGuard(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := replayGuard.AcceptClientHello(clientEncoded, share, sessionAuthKey)
	if err != nil {
		t.Fatalf("accept client hello: %v", err)
	}
	if !client.RequestsRootPreload() {
		t.Fatal("preload vector ClientHello did not set RequestRootPreload flag")
	}

	senderVerificationKey := vectorSenderVerificationKey(t)
	serverFrame := decodeB64(t, vector.ServerHelloFrameB64)
	parsed, err := ParseServerHello(serverFrame, client, checkedSender(t, senderVerificationKey))
	if err != nil {
		t.Fatalf("parse server hello with preload: %v", err)
	}
	assertBytes(t, "server body", parsed.Body(), decodeB64(t, vector.ServerBodyB64))
	assertBytes(t, "server header", parsed.SignedHeader(), decodeB64(t, vector.ServerHelloHeaderB64))
	assertBytes(t, "server signature", parsed.SignedHeader()[ServerHelloBodySize:], decodeB64(t, vector.ServerSignatureB64))
	assertBytes(t, "root preload ciphertext", parsed.RootPreloadCiphertext(), decodeB64(t, vector.RootPreloadCiphertextB64))

	receiverPrivate := newX25519Private(t, decodeB64(t, vector.ReceiverPrivateB64))
	receiverKeys, openedPreload, err := DeriveReceiverSession(receiverPrivate, sessionAuthKey, client, parsed)
	if err != nil {
		t.Fatalf("derive receiver session with preload: %v", err)
	}
	defer receiverKeys.Destroy()

	wantSession, err := ProtocolSessionIDFromBytes(decodeB64(t, vector.ProtocolSessionIDB64))
	if err != nil {
		t.Fatal(err)
	}
	if !receiverKeys.ProtocolSessionID().Equal(wantSession) {
		t.Fatal("derived protocol session identity differs from preload vector")
	}
	assertBytes(t, "transcript hash", receiverKeys.TranscriptHash().Bytes(), decodeB64(t, vector.TranscriptHashB64))
	assertBytes(t, "receiver-to-sender key", receiverKeys.ReceiverToSender().Bytes(), decodeB64(t, vector.ReceiverToSenderKeyB64))
	assertBytes(t, "sender-to-receiver key", receiverKeys.SenderToReceiver().Bytes(), decodeB64(t, vector.SenderToReceiverKeyB64))
	assertBytes(t, "root preload plaintext", openedPreload.Bytes(), decodeB64(t, vector.RootPreloadPlaintextB64))
	assertBytes(
		t,
		"root preload AAD",
		handshakeRootCatalogAAD(share, wantSession, uint32(len(parsed.RootPreloadCiphertext()))),
		decodeB64(t, vector.RootPreloadAADB64),
	)

	// Re-seal from sender inputs and verify exact byte-for-byte wire frame match.
	senderSeed := sequentialBytes(0x20, ed25519.SeedSize)
	senderSigningKey := ed25519.NewKeyFromSeed(senderSeed)
	senderPrivate := newX25519Private(t, decodeB64(t, vector.SenderPrivateB64))
	vectorPreload, err := NewPreloadedRootCatalog(decodeB64(t, vector.RootPreloadPlaintextB64))
	if err != nil {
		t.Fatalf("build vector preload: %v", err)
	}
	sealed, senderKeys, err := SealServerHello(
		client,
		parsed.SenderNonce(),
		senderPrivate,
		vector.InitialLaneID,
		senderSigningKey,
		sessionAuthKey,
		vectorPreload,
	)
	if err != nil {
		t.Fatalf("seal server hello against vector: %v", err)
	}
	defer senderKeys.Destroy()
	assertBytes(t, "sealed server hello frame", sealed.Encoded(), serverFrame)
	if !senderKeys.ReceiverToSender().Equal(receiverKeys.ReceiverToSender()) ||
		!senderKeys.SenderToReceiver().Equal(receiverKeys.SenderToReceiver()) {
		t.Fatal("sender keys differ from receiver keys on preload vector")
	}
}
