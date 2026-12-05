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

	client, err := NewClientHello(share, receiver, sequentialBytes(0x81, HandshakeNonceBytes), receiverPrivate.PublicKey(), authKey)
	if err != nil {
		t.Fatalf("build client hello: %v", err)
	}
	admitted := admitBuiltClient(t, client, share, authKey)

	preload := sequentialBytes(0x30, 128)
	server, senderKeys, err := SealServerHello(admitted, senderNonce, senderPrivate, 3, signingKey, authKey, preload)
	if err != nil {
		t.Fatalf("seal server hello with preload: %v", err)
	}
	defer senderKeys.Destroy()

	if !server.HasRootPreload() {
		t.Fatal("sealed server hello did not retain root preload")
	}
	if len(server.Encoded()) != ServerHelloSize+len(preload)+HandshakeRootPreloadTagBytes {
		t.Fatalf("encoded length = %d, want %d", len(server.Encoded()), ServerHelloSize+len(preload)+HandshakeRootPreloadTagBytes)
	}
	if _, err := DeriveSenderSession(senderPrivate, authKey, admitted, server); !errors.Is(err, ErrHandshakeInput) {
		t.Fatalf("DeriveSenderSession accepted server hello with root preload: %v", err)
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

	assertBytes(t, "root preload", openedPreload, preload)
	if !receiverKeys.ProtocolSessionID().Equal(senderKeys.ProtocolSessionID()) ||
		!receiverKeys.TranscriptHash().Equal(senderKeys.TranscriptHash()) ||
		!receiverKeys.ReceiverToSender().Equal(senderKeys.ReceiverToSender()) ||
		!receiverKeys.SenderToReceiver().Equal(senderKeys.SenderToReceiver()) {
		t.Fatal("sender and receiver derived different session keys with root preload")
	}

	// Tampering with ciphertext must fail closed and destroy derived traffic keys.
	tampered := server.Encoded()
	tampered[len(tampered)-1] ^= 0x01
	parsedTampered, err := ParseServerHello(tampered, client, verifier)
	if err != nil {
		t.Fatalf("parse tampered ciphertext frame: %v", err)
	}
	badKeys, badPreload, err := DeriveReceiverSession(receiverPrivate, authKey, client, parsedTampered)
	if !errors.Is(err, ErrServerHelloPreloadAuth) || badPreload != nil {
		t.Fatalf("tampered preload = (%v, %v), want ErrServerHelloPreloadAuth", badPreload, err)
	}
	if !badKeys.ReceiverToSender().Equal(TrafficKey{}) || !badKeys.SenderToReceiver().Equal(TrafficKey{}) {
		t.Fatal("failed preload auth returned live traffic keys")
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
		raw := make([]byte, ServerHelloSize+int(invalidLen))
		copy(raw[:ServerHelloBodySize], server.Body())
		binary.BigEndian.PutUint32(raw[ServerHelloBodySize-4:ServerHelloBodySize], invalidLen)
		digest := sha256.Sum256(raw[:ServerHelloBodySize])
		sig := ed25519.Sign(signingKey, append([]byte(serverHelloDomain), digest[:]...))
		copy(raw[ServerHelloBodySize:ServerHelloSize], sig)
		if _, err := ParseServerHello(raw, client, verifier); !errors.Is(err, ErrServerHelloMalformed) {
			t.Fatalf("invalid preload length %d: got %v, want ErrServerHelloMalformed", invalidLen, err)
		}
	}

	// Reject oversized preload and unadmitted client at sealing time.
	if _, _, err := SealServerHello(admitted, senderNonce, senderPrivate, 3, signingKey, authKey, make([]byte, MaxHandshakeRootPreloadBytes+1)); !errors.Is(err, ErrHandshakeInput) {
		t.Fatalf("oversized preload: got %v", err)
	}
	if _, _, err := SealServerHello(client, senderNonce, senderPrivate, 3, signingKey, authKey, preload); !errors.Is(err, ErrClientHelloReplay) {
		t.Fatalf("unadmitted client: got %v", err)
	}

	// Exact 16 KiB boundary succeeds, and empty preload seals as absent (177B).
	maxPreload := bytes.Repeat([]byte{0x5a}, MaxHandshakeRootPreloadBytes)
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
	assertBytes(t, "max root preload", openedMax, maxPreload)

	noPreloadServer, noPreloadKeys, err := SealServerHello(admitted, senderNonce, senderPrivate, 3, signingKey, authKey, nil)
	if err != nil {
		t.Fatalf("seal empty preload: %v", err)
	}
	defer noPreloadKeys.Destroy()
	if noPreloadServer.HasRootPreload() || len(noPreloadServer.Encoded()) != ServerHelloSize {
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
	share := mustShare(t, clientEncoded[5:5+16])
	replayGuard, err := NewClientHelloReplayGuard(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := replayGuard.AcceptClientHello(clientEncoded, share, sessionAuthKey)
	if err != nil {
		t.Fatalf("accept client hello: %v", err)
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
	assertBytes(t, "root preload plaintext", openedPreload, decodeB64(t, vector.RootPreloadPlaintextB64))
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
	sealed, senderKeys, err := SealServerHello(
		client,
		parsed.SenderNonce(),
		senderPrivate,
		vector.InitialLaneID,
		senderSigningKey,
		sessionAuthKey,
		decodeB64(t, vector.RootPreloadPlaintextB64),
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
