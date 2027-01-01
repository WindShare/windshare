package protocolcontract

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
)

// This package is deliberately test-only. It generates cross-runtime wire
// protocol vectors and binds shared protocol limits directly to core
// production constants so runtime-local budgets stay out of shared vectors and
// wire-level changes cannot silently drift.
var update = flag.Bool("update", false, "regenerate R0 v2 contract vectors")

const (
	vectorsDir           = "../../testvectors"
	updateVectorsCommand = "make vectors-update"

	wireVersion                         = 2
	sessionWireVersion                  = 4
	senderObjectWireVersion             = 3
	suite                               = 2
	chunkSize                           = 1 << 20
	minChunkSize                        = catalog.MinChunkSize
	maxChunkSize                        = catalog.MaxChunkSize
	maxFrameBytes                       = framechannel.MaxFrameSize
	maxOperationPlaintext               = protocolsession.MaxEnvelopePlaintextBytes
	maxFragmentPayload                  = contentflow.MaxFragmentPayloadBytes
	maxBlockRecordBytes                 = records.MaxBlockRecordObjectBytes
	maxCatalogPageBytes                 = catalog.MaxCatalogPayloadBytes
	maxCatalogPageEntries               = catalog.MaxCatalogPageEntries
	maxDirectoryEntries                 = catalog.MaxDirectoryEntries
	maxSelectedRoots                    = catalog.MaxSelectedRoots
	maxSelectedRootNameBytes            = catalog.MaxSelectedRootNamesBytes
	maxDescriptorBytes                  = catalog.MaxDescriptorObjectBytes
	maxFileBytes                 uint64 = catalog.MaxFileSize
	leaseTTLSeconds                     = int(content.LeaseTTL / time.Second)
	leaseRenewWindowSeconds             = int(content.LeaseRenewWindow / time.Second)
	leaseMaximumSeconds                 = int(content.MaxLeaseLifetime / time.Second)
	revisionGraceSeconds                = int(content.RevisionResumeGrace / time.Second)
	fragmentTimeoutSeconds              = int(contentflow.FragmentInactivityTimeout / time.Second)
	maxOpenBatch                        = content.MaxOpenRevisionBatch
	maxInitialRangesPerFile             = content.MaxInitialRangesPerFile
	maxInitialRangesPerOpen             = content.MaxInitialRangesPerRequest
	maxBlockRequestIndices              = content.MaxRequestedBlockIndices
	logicalLanesSession                 = protocolsession.DefaultMaxLogicalLanes
	senderCrashGraceSeconds             = 60
	relayChallengeSeconds               = 30
	joinStartingSeconds                 = 5
	clientHelloReplaySeconds            = int(protocolsession.ClientHelloReplayTTL / time.Second)
	operationReplayWindow               = protocolsession.OperationReplayWindow
	relaySessionTombstoneSeconds        = 60
	maxOpaqueCiphertextBytes            = framechannel.MaxFrameSize
	sessionCodeSenderStopped            = 0x1008
	v2RelayWebSocketPath                = "/v2/ws"

	domainSenderKey            = "windshare/v2 sender-key\x00"
	domainShareID              = "windshare/v2 share-id\x00"
	domainDescriptor           = "windshare/v2 object/descriptor"
	domainClientHello          = "windshare/v2 client-hello\x00"
	domainServerHello          = "windshare/v2 server-hello\x00"
	domainProtocolSession      = "windshare/v2 protocol-session\x00"
	domainHandshake            = "windshare/v2 handshake"
	domainHandshakeRootCatalog = "windshare/v2 handshake/root-catalog\x00"
	domainOperation            = "windshare/v2 operation-envelope\x00"
	domainLaneHello            = "windshare/v2 lane-hello\x00"
	domainLaneAccept           = "windshare/v2 lane-accept\x00"
	domainLaneReject           = "windshare/v2 lane-reject\x00"
	domainRegister             = "windshare/v2 relay-register\x00"
	domainResume               = "windshare/v2 relay-resume\x00"
	domainStop                 = "windshare/v2 relay-stop\x00"
	domainRelayIdentity        = "windshare/v2 relay-identity\x00"

	labelDescriptor           = "windshare/v2 descriptor"
	labelSessionAuth          = "windshare/v2 session-auth"
	labelHandshakeRootCatalog = "windshare/v2 handshake/root-catalog"
	labelTrafficR2S           = "windshare/v2 traffic/receiver-to-sender"
	labelTrafficS2R           = "windshare/v2 traffic/sender-to-receiver"
)

type vectorFile struct {
	Version     int    `json:"version"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	Cases       []any  `json:"cases"`
}

type fixture struct {
	readSecret    []byte
	edSeed        []byte
	edPrivate     ed25519.PrivateKey
	edPublic      ed25519.PublicKey
	pkHash        []byte
	shareInstance []byte
	shareIDRaw    []byte
	shareID       string
	syntheticRoot []byte
	directoryID   []byte
	fileID        []byte
	generation    []byte
	fileRevision  []byte
	operationID   uint64
	receiverID    []byte
	descriptorKey []byte
}

type descriptorObjectVector struct {
	Name                 string `json:"name"`
	Domain               string `json:"domain"`
	ContextB64           string `json:"contextB64"`
	ContextHashB64       string `json:"contextHashB64"`
	KeyB64               string `json:"keyB64"`
	NonceB64             string `json:"nonceB64"`
	CanonicalCBORB64     string `json:"canonicalCborB64"`
	AADB64               string `json:"aadB64"`
	SignaturePreimageB64 string `json:"signaturePreimageB64"`
	ObjectB64            string `json:"objectB64"`
}

type sealedDescriptor struct {
	context           []byte
	key               []byte
	nonce             []byte
	plain             []byte
	aad               []byte
	signaturePreimage []byte
	encoded           []byte
}

func TestR0VectorFilesUpToDate(t *testing.T) {
	files := buildVectorFiles(t)
	for _, file := range files {
		encoded, err := json.MarshalIndent(file, "", "  ")
		if err != nil {
			t.Fatalf("marshal %s: %v", file.Kind, err)
		}
		encoded = append(encoded, '\n')
		path := filepath.Join(vectorsDir, file.Kind+".json")
		if *update {
			if err := os.WriteFile(path, encoded, 0o644); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
			continue
		}
		committed, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s (run %s from the repository root): %v", path, updateVectorsCommand, err)
		}
		if !bytes.Equal(committed, encoded) {
			t.Fatalf("%s is stale; run %s from the repository root", path, updateVectorsCommand)
		}
	}
}

func TestR0ContractArithmetic(t *testing.T) {
	f := newFixture(t)
	if len(base64.RawURLEncoding.EncodeToString(slices.Concat([]byte{suite}, f.readSecret, f.pkHash))) != 44 || len(f.shareID) != 16 {
		t.Fatal("suite-02 fragment/share ID text widths changed")
	}
	if 28+aes.BlockSize+maxOperationPlaintext != maxFrameBytes {
		t.Fatalf("operation envelope limit no longer fills MaxFrameSize")
	}
	if 28+aes.BlockSize+44+maxFragmentPayload != maxFrameBytes {
		t.Fatalf("fragment payload limit no longer fills MaxFrameSize")
	}
	if maxCatalogPageEntries > maxDirectoryEntries {
		t.Fatal("one page cannot exceed the directory entry budget")
	}
	if maxSelectedRoots > maxDirectoryEntries || maxSelectedRootNameBytes < maxSelectedRoots {
		t.Fatal("selected-root transaction limits are internally inconsistent")
	}
	if leaseRenewWindowSeconds >= leaseTTLSeconds || revisionGraceSeconds < leaseTTLSeconds {
		t.Fatal("lease timing contract is internally inconsistent")
	}
	if (maxBlockRecordBytes+maxFragmentPayload-1)/maxFragmentPayload != 65 {
		t.Fatal("maximum block record no longer has the frozen fragment count")
	}
}

func TestCanonicalCBORHostileVariantsRejected(t *testing.T) {
	strictOptions := cbor.DecOptions{
		DupMapKey:   cbor.DupMapKeyEnforcedAPF,
		IndefLength: cbor.IndefLengthForbidden,
		TagsMd:      cbor.TagsForbidden,
	}
	mode, err := strictOptions.DecMode()
	if err != nil {
		t.Fatal(err)
	}
	accepts := func(encoded []byte) bool {
		var decoded any
		if err := mode.Unmarshal(encoded, &decoded); err != nil {
			return false
		}
		return bytes.Equal(canonical(t, decoded), encoded)
	}
	if !accepts([]byte{0xa1, 0x00, 0x01}) {
		t.Fatal("reference decoder rejected canonical map")
	}
	for name, hostile := range map[string][]byte{
		"non-minimal key": {0xa1, 0x18, 0x00, 0x01},
		"duplicate key":   {0xa2, 0x00, 0x01, 0x00, 0x02},
		"indefinite map":  {0xbf, 0x00, 0x01, 0xff},
		"tagged map":      {0xc0, 0xa1, 0x00, 0x01},
		"trailing byte":   {0xa1, 0x00, 0x01, 0x00},
	} {
		t.Run(name, func(t *testing.T) {
			if accepts(hostile) {
				t.Fatal("hostile CBOR was accepted as canonical")
			}
		})
	}
}

func buildVectorFiles(t *testing.T) []vectorFile {
	f := newFixture(t)
	descriptor := buildDescriptorObject(t, f)
	block := canonicalBlockRecord(t, f)
	return []vectorFile{
		{Version: 1, Kind: "pairing", Description: "Pickup codes, service endpoints and public SPAKE2 inputs for WindShare pairing.", Cases: pairingCases(t)},
		{Version: 1, Kind: "pairing-wire", Description: "Binary pairing messages by WebSocket direction. Payloads are synthetic, not cryptographic fixtures.", Cases: pairingWireCases(t)},
		{Version: 3, Kind: "turn-control", Description: "Direction-bound TURN demand, service role, grant renewal and issuer recheck timing.", Cases: turnControlCases(t)},
		{Version: 1, Kind: "v2-identity", Description: "Suite 0x02 link identity and domain-separated HKDF contract.", Cases: []any{identityCase(t, f)}},
		{Version: 1, Kind: "v2-descriptor-object", Description: "Version-3 bootstrap descriptor with canonical CBOR, AES-GCM and a sender signature.", Cases: []any{descriptor.vector()}},
		{Version: 1, Kind: "v2-content-payloads", Description: "Canonical CBOR payloads carried by authenticated online sessions.", Cases: contentPayloadCases(t, f, block)},
		{Version: 1, Kind: "v2-session", Description: "Canonical v2 relay endpoint/identity, purpose-bound register/resume/stop proofs, relay control-frame and proof refusals, connection probes, route controls, lane admission, X25519 transcript, traffic keys and sender controls.", Cases: sessionCases(t, f, descriptor.encoded)},
		{Version: 1, Kind: "v2-session-controls", Description: "Authenticated reachability session control messages with envelope authentication.", Cases: sessionControlCases(t, f)},
		{Version: 1, Kind: "v2-fragment", Description: "Authenticated BLOCK_FRAGMENT fixed layout and allocation limits.", Cases: fragmentCases(f, block)},
		{Version: 1, Kind: "v2-semantics", Description: "Cross-runtime wire protocol limits, error domains, relay route lifecycle, and session operation/sequence contracts.", Cases: semanticCases(t)},
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	sequence := func(first byte, n int) []byte {
		out := make([]byte, n)
		for i := range out {
			out[i] = first + byte(i)
		}
		return out
	}
	seed := sequence(0x20, ed25519.SeedSize)
	private := ed25519.NewKeyFromSeed(seed)
	public := slices.Clone(private.Public().(ed25519.PublicKey))
	pkHash := first(hash(append([]byte(domainSenderKey), public...)), 16)
	shareInstance := sequence(0x40, 16)
	shareIDRaw := first(hash(slices.Concat([]byte(domainShareID), pkHash)), 12)
	readSecret := sequence(0x00, 16)
	fileID := sequence(0x70, 16)
	revision := sequence(0x90, 16)
	return &fixture{
		readSecret:    readSecret,
		edSeed:        seed,
		edPrivate:     private,
		edPublic:      public,
		pkHash:        pkHash,
		shareInstance: shareInstance,
		shareIDRaw:    shareIDRaw,
		shareID:       base64.RawURLEncoding.EncodeToString(shareIDRaw),
		syntheticRoot: sequence(0x50, 16),
		directoryID:   sequence(0x60, 16),
		fileID:        fileID,
		generation:    sequence(0x80, 16),
		fileRevision:  revision,
		operationID:   0x0102030405060708,
		receiverID:    sequence(0xc0, 16),
		descriptorKey: derive(t, readSecret, labelDescriptor, pkHash),
	}
}

func identityCase(t *testing.T, f *fixture) any {
	t.Helper()
	keyRaw := slices.Concat([]byte{suite}, f.readSecret, f.pkHash)
	return map[string]any{
		"name":               "suite-02-link-and-keys",
		"suite":              suite,
		"readSecretB64":      b64(f.readSecret),
		"senderSeedB64":      b64(f.edSeed),
		"senderPublicKeyB64": b64(f.edPublic),
		"pkHashB64":          b64(f.pkHash),
		"shareInstanceB64":   b64(f.shareInstance),
		"shareIdRawB64":      b64(f.shareIDRaw),
		"shareId":            f.shareID,
		"keyString":          base64.RawURLEncoding.EncodeToString(keyRaw),
		"links":              capabilityLinkCases(t, f),
		"rejectedPortable":   rejectedPortableCases(t, f),
		"copiedLinks":        copiedCapabilityLinkCases(t, f),
		"descriptorKeyB64":   b64(f.descriptorKey),
		"fileIdB64":          b64(f.fileID),
	}
}

func buildDescriptorObject(t *testing.T, f *fixture) sealedDescriptor {
	t.Helper()
	descriptor := map[uint64]any{
		0: uint64(1), 1: uint64(2), 2: uint64(2), 3: f.shareInstance,
		4: f.syntheticRoot, 5: uint64(chunkSize), 6: uint64(0x07),
		7: []byte(f.edPublic), 8: uint64(1700000000), 9: "windshare/path/v3-unicode-15.0.0",
	}
	context := slices.Concat([]byte{suite}, f.pkHash, f.shareIDRaw)
	plain := canonical(t, descriptor)
	nonce := fixed(0xd0, 12)
	block, err := aes.NewCipher(f.descriptorKey)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	header := make([]byte, 8)
	header[0] = senderObjectWireVersion
	binary.BigEndian.PutUint32(header[4:], uint32(len(plain)+aead.Overhead()))
	contextHash := hash(context)
	aad := slices.Concat([]byte(domainDescriptor), []byte{0}, contextHash, header)
	sealed := aead.Seal(nil, nonce, plain, aad)
	prefix := slices.Concat(header, nonce, sealed)
	preimage := slices.Concat([]byte(domainDescriptor), []byte{0}, contextHash, hash(prefix))
	signature := ed25519.Sign(f.edPrivate, preimage)
	return sealedDescriptor{
		context: context, key: f.descriptorKey, nonce: nonce, plain: plain, aad: aad,
		signaturePreimage: preimage, encoded: slices.Concat(prefix, signature),
	}
}

func (descriptor sealedDescriptor) vector() descriptorObjectVector {
	return descriptorObjectVector{
		Name:                 domainDescriptor,
		Domain:               domainDescriptor,
		ContextB64:           b64(descriptor.context),
		ContextHashB64:       b64(hash(descriptor.context)),
		KeyB64:               b64(descriptor.key),
		NonceB64:             b64(descriptor.nonce),
		CanonicalCBORB64:     b64(descriptor.plain),
		AADB64:               b64(descriptor.aad),
		SignaturePreimageB64: b64(descriptor.signaturePreimage),
		ObjectB64:            b64(descriptor.encoded),
	}
}

func canonicalCatalogPage(t *testing.T, f *fixture) []byte {
	t.Helper()
	entries := []any{
		[]any{uint64(1), f.directoryID, "photos", nil, int64(1700000100), uint64(0), uint64(1)},
		[]any{uint64(2), f.fileID, "readme.txt", uint64(2097175), int64(1700000200), uint64(123000000), uint64(2)},
	}
	page := map[uint64]any{
		0: uint64(1), 1: f.shareInstance, 2: f.syntheticRoot, 3: f.generation,
		4: uint64(0), 5: uint64(1), 6: make([]byte, 32), 7: entries, 8: uint64(0),
	}
	return canonical(t, page)
}

func contentPayloadCases(t *testing.T, f *fixture, block []byte) []any {
	t.Helper()
	directoryFailure := map[uint64]any{
		0: uint64(2), 1: f.shareInstance, 2: f.directoryID, 3: fixed(0xa0, 16),
		4: uint64(0x2007), 5: true, 6: uint64(1000),
	}
	type contentPayloadVector struct {
		Name             string `json:"name"`
		CanonicalCBORB64 string `json:"canonicalCborB64"`
	}
	return []any{
		contentPayloadVector{"catalog-page", b64(canonicalCatalogPage(t, f))},
		contentPayloadVector{"directory-failure", b64(canonical(t, directoryFailure))},
		contentPayloadVector{"file-revision", b64(canonicalFileRevision(t, f))},
		contentPayloadVector{"block-record", b64(block)},
	}
}

func canonicalFileRevision(t *testing.T, f *fixture) []byte {
	t.Helper()
	revision := map[uint64]any{
		0: uint64(2), 1: f.shareInstance, 2: f.fileID, 3: f.fileRevision,
		4: uint64(2097175), 5: int64(1700000200), 6: uint64(123000000), 7: uint64(2),
		8: fixed(0xa4, 32),
	}
	return canonical(t, revision)
}

func canonicalBlockRecord(t *testing.T, f *fixture) []byte {
	t.Helper()
	data := []byte("WindShare v2 last block")
	block := map[uint64]any{
		0: uint64(1), 1: f.shareInstance, 2: f.fileID, 3: f.fileRevision,
		4: uint64(2), 5: data,
	}
	return canonical(t, block)
}

func sessionCases(t *testing.T, f *fixture, descriptor []byte) []any {
	t.Helper()
	receiverPrivate := fixed(0x11, 32)
	senderPrivate := fixed(0x51, 32)
	curve := ecdh.X25519()
	receiverKey, err := curve.NewPrivateKey(receiverPrivate)
	if err != nil {
		t.Fatal(err)
	}
	senderKey, err := curve.NewPrivateKey(senderPrivate)
	if err != nil {
		t.Fatal(err)
	}
	sessionAuth := derive(t, f.readSecret, labelSessionAuth, f.shareInstance)
	clientBody := slices.Concat(
		[]byte("WS2C"), []byte{sessionWireVersion, byte(protocolsession.ClientHelloFlagsNone)}, f.shareInstance, f.receiverID,
		fixed(0x91, 32), receiverKey.PublicKey().Bytes(),
	)
	clientProof := hmacSHA256(sessionAuth, slices.Concat([]byte(domainClientHello), hash(clientBody)))
	clientHello := slices.Concat(clientBody, clientProof)
	laneID := uint32(0x01020304)
	serverBody := slices.Concat(
		[]byte("WS2S"), []byte{sessionWireVersion}, hash(clientHello), fixed(0x71, 32),
		senderKey.PublicKey().Bytes(), u32(laneID), u32(0), u32(0),
	)
	serverSignature := ed25519.Sign(f.edPrivate, slices.Concat([]byte(domainServerHello), hash(serverBody)))
	serverHello := slices.Concat(serverBody, serverSignature)
	transcriptHash := hash(slices.Concat(clientHello, serverHello))
	protocolSessionID := first(hash(slices.Concat([]byte(domainProtocolSession), transcriptHash)), 16)
	shared, err := receiverKey.ECDH(senderKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	handshakeInfo := string(slices.Concat([]byte(domainHandshake), []byte{0}, transcriptHash))
	handshake, err := hkdf.Key(sha256.New, shared, sessionAuth, handshakeInfo, 32)
	if err != nil {
		t.Fatal(err)
	}
	r2s := derive(t, handshake, labelTrafficR2S, transcriptHash)
	s2r := derive(t, handshake, labelTrafficS2R, transcriptHash)

	preloadClientBody := slices.Concat(
		[]byte("WS2C"), []byte{sessionWireVersion, byte(protocolsession.ClientHelloFlagRequestRootPreload)}, f.shareInstance, f.receiverID,
		fixed(0x91, 32), receiverKey.PublicKey().Bytes(),
	)
	preloadClientProof := hmacSHA256(sessionAuth, slices.Concat([]byte(domainClientHello), hash(preloadClientBody)))
	preloadClientHello := slices.Concat(preloadClientBody, preloadClientProof)
	rootPreloadPlain := canonicalCatalogPage(t, f)
	rootPreloadCiphertextLen := uint32(len(rootPreloadPlain) + 16)
	preloadServerBody := slices.Concat(
		[]byte("WS2S"), []byte{sessionWireVersion}, hash(preloadClientHello), fixed(0x71, 32),
		senderKey.PublicKey().Bytes(), u32(laneID), u32(0), u32(rootPreloadCiphertextLen),
	)
	preloadServerSignature := ed25519.Sign(f.edPrivate, slices.Concat([]byte(domainServerHello), hash(preloadServerBody)))
	preloadServerHeader := slices.Concat(preloadServerBody, preloadServerSignature)
	preloadTranscriptHash := hash(slices.Concat(preloadClientHello, preloadServerHeader))
	preloadProtocolSessionID := first(hash(slices.Concat([]byte(domainProtocolSession), preloadTranscriptHash)), 16)
	preloadHandshakeInfo := string(slices.Concat([]byte(domainHandshake), []byte{0}, preloadTranscriptHash))
	preloadHandshake, err := hkdf.Key(sha256.New, shared, sessionAuth, preloadHandshakeInfo, 32)
	if err != nil {
		t.Fatal(err)
	}
	preloadR2S := derive(t, preloadHandshake, labelTrafficR2S, preloadTranscriptHash)
	preloadS2R := derive(t, preloadHandshake, labelTrafficS2R, preloadTranscriptHash)
	preloadKey := derive(t, preloadHandshake, labelHandshakeRootCatalog, preloadTranscriptHash)
	preloadAAD := slices.Concat(
		[]byte(domainHandshakeRootCatalog), []byte{sessionWireVersion},
		f.shareInstance, preloadProtocolSessionID, u32(rootPreloadCiphertextLen),
	)
	preloadBlock, err := aes.NewCipher(preloadKey)
	if err != nil {
		t.Fatal(err)
	}
	preloadAEAD, err := cipher.NewGCM(preloadBlock)
	if err != nil {
		t.Fatal(err)
	}
	preloadCiphertext := preloadAEAD.Seal(nil, make([]byte, 12), rootPreloadPlain, preloadAAD)
	preloadServerFrame := slices.Concat(preloadServerHeader, preloadCiphertext)

	terminalUnsigned := map[uint64]any{0: uint64(1), 1: uint64(sessionCodeSenderStopped), 2: "Sender stopped"}
	terminalUnsignedBytes := canonical(t, terminalUnsigned)
	terminalPlain := canonical(t, map[uint64]any{0: uint64(11), 1: nil, 2: cbor.RawMessage(terminalUnsignedBytes)})
	envelopeNonce := fixed(0x31, 12)
	envelope, envelopeAAD := sealEnvelope(t, s2r, f.shareInstance, protocolSessionID, laneID, 0, 1, 2, envelopeNonce, terminalPlain)

	operationErrorUnsigned := map[uint64]any{
		0: uint64(1), 1: uint64(3), 2: uint64(0x3007), 3: false, 4: nil, 5: "Source revision drifted",
	}
	operationErrorUnsignedBytes := canonical(t, operationErrorUnsigned)
	operationErrorPlain := canonical(t, map[uint64]any{0: uint64(10), 1: f.operationID, 2: cbor.RawMessage(operationErrorUnsignedBytes)})
	operationErrorNonce := fixed(0x41, 12)
	operationErrorEnvelope, operationErrorAAD := sealEnvelope(
		t, s2r, f.shareInstance, protocolSessionID, laneID, 0, 1, 0, operationErrorNonce, operationErrorPlain,
	)

	grantOperationID := uint64(0x1112131415161718)
	attachedLaneID := uint32(0x05060708)
	attachedLaneEpoch := uint32(1)
	attachNonce := fixed(0x61, 16)
	grantUnsigned := map[uint64]any{
		0: uint64(1), 1: uint64(1), 2: uint64(attachedLaneID), 3: uint64(attachedLaneEpoch), 4: attachNonce,
	}
	grantUnsignedBytes := canonical(t, grantUnsigned)
	grantPlain := canonical(t, map[uint64]any{0: uint64(12), 1: grantOperationID, 2: cbor.RawMessage(grantUnsignedBytes)})
	grantEnvelope, grantAAD := sealEnvelope(
		t, s2r, f.shareInstance, protocolSessionID, laneID, 0, 1, 1, fixed(0x51, 12), grantPlain,
	)
	laneHelloBase := slices.Concat(
		[]byte("WS2A"), []byte{sessionWireVersion}, f.shareInstance, protocolSessionID,
		u32(attachedLaneID), u32(attachedLaneEpoch), u64(grantOperationID), attachNonce,
	)
	laneHelloProof := hmacSHA256(r2s, slices.Concat([]byte(domainLaneHello), laneHelloBase))
	laneHello := slices.Concat(laneHelloBase, laneHelloProof)
	laneAckBody := slices.Concat([]byte("WS2B"), []byte{sessionWireVersion}, hash(laneHello), fixed(0x81, 16))
	laneAckSignature := ed25519.Sign(f.edPrivate, slices.Concat([]byte(domainLaneAccept), hash(laneAckBody)))
	laneAck := slices.Concat(laneAckBody, laneAckSignature)
	laneRejectCode := byte(5)
	laneRejectRetryMilliseconds := uint32(1000)
	laneRejectBody := slices.Concat(
		[]byte("WS2N"), []byte{sessionWireVersion, laneRejectCode, 0, 0}, hash(laneHello),
		u32(laneRejectRetryMilliseconds),
	)
	laneRejectSignature := ed25519.Sign(f.edPrivate, slices.Concat([]byte(domainLaneReject), hash(laneRejectBody)))
	laneReject := slices.Concat(laneRejectBody, laneRejectSignature)

	revisionPayload := canonicalFileRevision(t, f)
	openOperationID := uint64(0x2122232425262728)
	leaseID := fixed(0xb1, 16)
	openResultsUnsigned := map[uint64]any{
		0: uint64(1), 1: []any{[]any{f.fileID, uint64(0), revisionPayload, leaseID, uint64(leaseTTLSeconds * 1000), uint64(leaseRenewWindowSeconds * 1000)}},
	}
	openResultsUnsignedBytes := canonical(t, openResultsUnsigned)
	openResultsPlain := canonical(t, map[uint64]any{0: uint64(4), 1: openOperationID, 2: cbor.RawMessage(openResultsUnsignedBytes)})
	openResultsEnvelope, openResultsAAD := sealEnvelope(
		t, s2r, f.shareInstance, protocolSessionID, attachedLaneID, attachedLaneEpoch, 1, 0, fixed(0x91, 12), openResultsPlain,
	)

	renewOperationID := uint64(0x3132333435363738)
	leaseResultUnsigned := map[uint64]any{
		0: uint64(1), 1: leaseID, 2: uint64(leaseTTLSeconds * 1000), 3: uint64(leaseRenewWindowSeconds * 1000),
	}
	leaseResultUnsignedBytes := canonical(t, leaseResultUnsigned)
	leaseResultPlain := canonical(t, map[uint64]any{0: uint64(15), 1: renewOperationID, 2: cbor.RawMessage(leaseResultUnsignedBytes)})
	leaseResultEnvelope, leaseResultAAD := sealEnvelope(
		t, s2r, f.shareInstance, protocolSessionID, attachedLaneID, attachedLaneEpoch,
		1, 1, fixed(0xa1, 12), leaseResultPlain,
	)

	descriptorDigest := hash(descriptor)
	resumeToken := fixed(0xa1, 32)
	resumeHash := hash(resumeToken)
	relayBaseURL := "HTTPS://RELAY.EXAMPLE:443/base/?token=a%20b"
	relayDialEndpoint, relayIdentityEndpoint, err := canonicalV2RelayEndpoints(relayBaseURL)
	if err != nil {
		t.Fatalf("canonicalize relay fixture: %v", err)
	}
	relayIdentity := hash(slices.Concat([]byte(domainRelayIdentity), []byte(relayIdentityEndpoint)))
	expires := uint64(1700000030)
	registerPreimage := slices.Concat(
		[]byte(domainRegister), f.shareIDRaw, f.shareInstance, f.pkHash, descriptorDigest,
		resumeHash, relayIdentity, fixed(0x01, 16), fixed(0x21, 32), u64(expires),
	)
	registerSignature := ed25519.Sign(f.edPrivate, registerPreimage)
	registerInit := slices.Concat(
		[]byte("WS2R"), []byte{wireVersion, 0, 0, 0}, f.shareIDRaw, f.shareInstance,
		f.pkHash, descriptorDigest, resumeHash,
	)
	registerChallenge := slices.Concat(
		[]byte("WS2Q"), []byte{wireVersion, 0, 0, 0}, fixed(0x01, 16), fixed(0x21, 32), u64(expires),
	)
	registerProof := slices.Concat(
		[]byte("WS2P"), []byte{wireVersion, 0, 0, 0}, f.edPublic, registerSignature,
	)
	registered := slices.Concat(
		[]byte("WS2K"), []byte{wireVersion, 0, 0, 0}, f.shareIDRaw, f.shareInstance, descriptorDigest,
	)
	join := slices.Concat([]byte("WS2J"), []byte{wireVersion, 0, 0, 0}, f.shareIDRaw)
	descriptorUpload := encodeDescriptorUpload(descriptor)
	descriptorDelivery := encodeDescriptorDelivery(fixed(0xe1, 8), descriptor)
	resumeChallengeID := fixed(0x02, 16)
	resumeChallengeNonce := fixed(0x42, 32)
	resumeExpires := expires + 1
	resumeInit := slices.Concat(
		[]byte("WS2R"), []byte{wireVersion, 1, 0, 0}, f.shareIDRaw, f.shareInstance,
		f.pkHash, descriptorDigest, resumeHash,
	)
	resumeChallenge := slices.Concat(
		[]byte("WS2Q"), []byte{wireVersion, 1, 0, 0}, resumeChallengeID,
		resumeChallengeNonce, u64(resumeExpires),
	)
	resumePreimage := slices.Concat(
		[]byte(domainResume), f.shareIDRaw, f.shareInstance, f.pkHash, descriptorDigest,
		resumeHash, relayIdentity, resumeChallengeID, resumeChallengeNonce, u64(resumeExpires),
	)
	resumeSignature := ed25519.Sign(f.edPrivate, resumePreimage)
	resumeProof := slices.Concat(
		[]byte("WS2P"), []byte{wireVersion, 1, 0, 0}, f.edPublic, resumeSignature,
	)
	resumeCredential := slices.Concat([]byte("WS2T"), []byte{wireVersion, 0, 0, 0}, resumeToken)
	stopID := fixed(0x62, 16)
	stopChallengeID := fixed(0x72, 16)
	stopChallengeNonce := fixed(0x82, 32)
	stopExpires := expires + 2
	stopInit := slices.Concat(
		[]byte("WS2X"), []byte{wireVersion, 0, 0, 0}, f.shareIDRaw, f.shareInstance,
		f.pkHash, relayIdentity, stopID,
	)
	stopChallenge := slices.Concat(
		[]byte("WS2Q"), []byte{wireVersion, 2, 0, 0}, stopChallengeID,
		stopChallengeNonce, u64(stopExpires),
	)
	stopPreimage := slices.Concat(
		[]byte(domainStop), f.shareIDRaw, f.shareInstance, f.pkHash, relayIdentity, stopID,
		stopChallengeID, stopChallengeNonce, u64(stopExpires),
	)
	stopSignature := ed25519.Sign(f.edPrivate, stopPreimage)
	stopProof := slices.Concat(
		[]byte("WS2V"), []byte{wireVersion, 0, 0, 0}, f.edPublic, stopSignature,
	)
	stopped := slices.Concat([]byte("WS2Y"), []byte{wireVersion, 0, 0, 0}, stopID)
	opaqueRelaySessionID := fixed(0xe1, 8)
	opaqueCiphertext := fixed(0xc1, 37)
	opaqueRoute := slices.Concat(
		[]byte("WS2O"), []byte{wireVersion, 0, 0, 0}, opaqueRelaySessionID,
		u32(uint32(len(opaqueCiphertext))), opaqueCiphertext,
	)
	sessionRetired := slices.Concat(
		[]byte("WS2F"), []byte{wireVersion, 0, 0, 0}, opaqueRelaySessionID,
	)
	sessionCredit := slices.Concat(
		[]byte("WS2W"), []byte{wireVersion, 0, 0, 0}, opaqueRelaySessionID, u32(2), u32(100),
	)
	sessionAdmitted := slices.Concat(
		[]byte("WS2M"), []byte{wireVersion, 0, 0, 0}, opaqueRelaySessionID,
	)
	stoppedError := slices.Concat(
		[]byte("WS2E"), []byte{wireVersion, 0}, u16(11), u32(0),
	)
	resumeStaleError := slices.Concat(
		[]byte("WS2E"), []byte{wireVersion, 0}, u16(12), u32(0),
	)
	connectionProbeNonce := uint64(0x0102030405060708)
	connectionProbe := slices.Concat(
		[]byte("WS2H"), []byte{wireVersion, 0, 0, 0}, u64(connectionProbeNonce),
	)
	connectionProbeAck := slices.Concat(
		[]byte("WS2A"), []byte{wireVersion, 0, 0, 0}, u64(connectionProbeNonce),
	)
	relayControls := relayControlFixture{
		f: f, descriptor: descriptor, relayIdentity: relayIdentity, resumeHash: resumeHash, expires: expires,
	}

	registrationVector := map[string]any{
		"name": "fresh-relay-registration-proof", "relayBaseUrl": relayBaseURL,
		"dialEndpoint": relayDialEndpoint, "relayIdentityEndpoint": relayIdentityEndpoint,
		"descriptorDigestB64": b64(descriptorDigest), "resumeTokenB64": b64(resumeToken),
		"resumeTokenHashB64": b64(resumeHash), "relayIdentityB64": b64(relayIdentity),
		"challengeIdB64": b64(fixed(0x01, 16)), "challengeNonceB64": b64(fixed(0x21, 32)),
		"expiresAt": fmt.Sprint(expires), "preimageB64": b64(registerPreimage), "signatureB64": b64(registerSignature),
		"registerInitB64": b64(registerInit), "registerChallengeB64": b64(registerChallenge),
		"registerProofB64": b64(registerProof), "descriptorUploadB64": b64(descriptorUpload),
		"registeredB64": b64(registered), "joinB64": b64(join),
		"relaySessionIdB64": b64(fixed(0xe1, 8)), "descriptorDeliveryB64": b64(descriptorDelivery),
		"resumeChallengeIdB64": b64(resumeChallengeID), "resumeChallengeNonceB64": b64(resumeChallengeNonce),
		"resumeExpiresAt": fmt.Sprint(resumeExpires), "resumeInitB64": b64(resumeInit),
		"resumeChallengeB64": b64(resumeChallenge), "resumePreimageB64": b64(resumePreimage),
		"resumeSignatureB64": b64(resumeSignature), "resumeProofB64": b64(resumeProof),
		"resumeCredentialB64": b64(resumeCredential), "stopIdB64": b64(stopID),
		"stopChallengeIdB64": b64(stopChallengeID), "stopChallengeNonceB64": b64(stopChallengeNonce),
		"stopExpiresAt": fmt.Sprint(stopExpires), "stopInitB64": b64(stopInit),
		"stopChallengeB64": b64(stopChallenge), "stopPreimageB64": b64(stopPreimage),
		"stopSignatureB64": b64(stopSignature), "stopProofB64": b64(stopProof), "stoppedB64": b64(stopped),
		"opaqueRelaySessionIdB64": b64(opaqueRelaySessionID), "opaqueCiphertextB64": b64(opaqueCiphertext),
		"opaqueRouteB64": b64(opaqueRoute), "sessionRetiredB64": b64(sessionRetired),
		"sessionCreditB64": b64(sessionCredit), "sessionAdmittedB64": b64(sessionAdmitted),
		"sessionRetiredRelaySessionIdB64": b64(opaqueRelaySessionID), "stoppedErrorB64": b64(stoppedError),
		"resumeStaleErrorB64": b64(resumeStaleError), "connectionProbeNonce": fmt.Sprint(connectionProbeNonce),
		"connectionProbeB64": b64(connectionProbe), "connectionProbeAckB64": b64(connectionProbeAck),
	}

	return []any{
		map[string]any{
			"name": "v2-relay-endpoint-normalization", "cases": v2RelayEndpointCases(),
		},
		map[string]any{
			"name": "v2-relay-share-routing", "cases": v2RelayShareRoutingCases(),
		},
		map[string]any{
			"name":               "sender-authenticated-x25519-transcript",
			"receiverPrivateB64": b64(receiverPrivate), "receiverPublicB64": b64(receiverKey.PublicKey().Bytes()),
			"senderPrivateB64": b64(senderPrivate), "senderPublicB64": b64(senderKey.PublicKey().Bytes()),
			"sessionAuthKeyB64": b64(sessionAuth), "clientBodyB64": b64(clientBody), "clientProofB64": b64(clientProof),
			"clientHelloB64": b64(clientHello), "serverBodyB64": b64(serverBody), "serverSignatureB64": b64(serverSignature),
			"serverHelloB64": b64(serverHello), "transcriptHashB64": b64(transcriptHash),
			"protocolSessionIdB64": b64(protocolSessionID), "sharedSecretB64": b64(shared),
			"handshakeSecretB64": b64(handshake), "receiverToSenderKeyB64": b64(r2s), "senderToReceiverKeyB64": b64(s2r),
			"initialLaneId": laneID, "initialLaneEpoch": uint32(0),
		},
		map[string]any{
			"name":               "sender-authenticated-x25519-transcript-with-root-preload",
			"receiverPrivateB64": b64(receiverPrivate), "receiverPublicB64": b64(receiverKey.PublicKey().Bytes()),
			"senderPrivateB64": b64(senderPrivate), "senderPublicB64": b64(senderKey.PublicKey().Bytes()),
			"sessionAuthKeyB64": b64(sessionAuth), "clientHelloB64": b64(preloadClientHello),
			"serverBodyB64": b64(preloadServerBody), "serverSignatureB64": b64(preloadServerSignature),
			"serverHelloHeaderB64": b64(preloadServerHeader), "serverHelloFrameB64": b64(preloadServerFrame),
			"transcriptHashB64": b64(preloadTranscriptHash), "protocolSessionIdB64": b64(preloadProtocolSessionID),
			"handshakeSecretB64": b64(preloadHandshake), "receiverToSenderKeyB64": b64(preloadR2S),
			"senderToReceiverKeyB64": b64(preloadS2R), "rootPreloadKeyB64": b64(preloadKey),
			"rootPreloadAadB64": b64(preloadAAD), "rootPreloadPlaintextB64": b64(rootPreloadPlain),
			"rootPreloadCiphertextB64": b64(preloadCiphertext),
			"initialLaneId":            laneID, "initialLaneEpoch": uint32(0),
		},
		registrationVector,
		relayCapacityRegistrationVector(f, registrationVector),
		descriptorUploadAuthorizationVectors(f, descriptor, relayIdentity, resumeHash, expires),
		relayControlFrameDecodingVectors(relayControls),
		relayControlProofVectors(relayControls),
		relayCapacityDecodingVectors(relayControls),
		relayCapacityProofVectors(relayControls),
		relayCapacityDescriptorVectors(f, descriptorUploadAuthorizationVectors(f, descriptor, relayIdentity, resumeHash, expires)),
		relaySessionCreditVectors(opaqueRelaySessionID),
		relayDeliveryConsumedVectors(opaqueRelaySessionID),
		relayDeliveryTotalsVectors(opaqueRelaySessionID, "relay-settlement-notice", "WS2N"),
		relayDeliveryTotalsVectors(opaqueRelaySessionID, "relay-settlement-ack", "WS2S"),
		map[string]any{
			"name": "sender-signed-operation-error", "shareInstanceB64": b64(f.shareInstance),
			"protocolSessionIdB64": b64(protocolSessionID), "laneId": laneID, "laneEpoch": uint32(0), "sequence": "0",
			"operationId": fmt.Sprint(f.operationID), "trafficKeyB64": b64(s2r),
			"semanticBodyCborB64": b64(operationErrorUnsignedBytes),
			"plaintextB64":        b64(operationErrorPlain), "nonceB64": b64(operationErrorNonce), "aadB64": b64(operationErrorAAD), "envelopeB64": b64(operationErrorEnvelope),
		},
		map[string]any{
			"name": "sender-granted-lane-attach", "shareInstanceB64": b64(f.shareInstance),
			"protocolSessionIdB64": b64(protocolSessionID), "grantLaneId": laneID, "grantLaneEpoch": uint32(0), "grantSequence": "1",
			"attachedLaneId": attachedLaneID, "attachedLaneEpoch": attachedLaneEpoch, "grantOperationId": fmt.Sprint(grantOperationID),
			"attachNonceB64": b64(attachNonce), "receiverToSenderKeyB64": b64(r2s), "senderToReceiverKeyB64": b64(s2r),
			"grantSemanticBodyCborB64": b64(grantUnsignedBytes),
			"grantPlaintextB64":        b64(grantPlain), "grantAadB64": b64(grantAAD), "grantEnvelopeB64": b64(grantEnvelope),
			"laneHelloBaseB64": b64(laneHelloBase), "laneHelloProofB64": b64(laneHelloProof), "laneHelloB64": b64(laneHello),
			"laneAckBodyB64": b64(laneAckBody), "laneAckSignatureB64": b64(laneAckSignature), "laneAckB64": b64(laneAck),
			"laneRejectCode": laneRejectCode, "laneRejectRetryAfterMilliseconds": laneRejectRetryMilliseconds,
			"laneRejectBodyB64": b64(laneRejectBody), "laneRejectSignatureB64": b64(laneRejectSignature),
			"laneRejectB64": b64(laneReject),
		},
		map[string]any{
			"name": "relative-lease-open-results", "shareInstanceB64": b64(f.shareInstance),
			"protocolSessionIdB64": b64(protocolSessionID), "laneId": attachedLaneID, "laneEpoch": attachedLaneEpoch, "sequence": "0",
			"operationId": fmt.Sprint(openOperationID), "fileIdB64": b64(f.fileID), "revisionObjectB64": b64(revisionPayload),
			"leaseIdB64": b64(leaseID), "leaseTtlMilliseconds": fmt.Sprint(leaseTTLSeconds * 1000), "renewAfterMilliseconds": fmt.Sprint(leaseRenewWindowSeconds * 1000),
			"trafficKeyB64": b64(s2r), "semanticBodyCborB64": b64(openResultsUnsignedBytes),
			"plaintextB64": b64(openResultsPlain), "nonceB64": b64(fixed(0x91, 12)), "aadB64": b64(openResultsAAD), "envelopeB64": b64(openResultsEnvelope),
		},
		map[string]any{
			"name": "renew-lease-result", "shareInstanceB64": b64(f.shareInstance),
			"protocolSessionIdB64": b64(protocolSessionID), "laneId": attachedLaneID,
			"laneEpoch": attachedLaneEpoch, "sequence": "1", "operationId": fmt.Sprint(renewOperationID),
			"leaseIdB64": b64(leaseID), "leaseTtlMilliseconds": fmt.Sprint(leaseTTLSeconds * 1000),
			"renewAfterMilliseconds": fmt.Sprint(leaseRenewWindowSeconds * 1000),
			"trafficKeyB64":          b64(s2r), "semanticBodyCborB64": b64(leaseResultUnsignedBytes),
			"plaintextB64": b64(leaseResultPlain), "nonceB64": b64(fixed(0xa1, 12)),
			"aadB64": b64(leaseResultAAD), "envelopeB64": b64(leaseResultEnvelope),
		},
		map[string]any{
			"name": "sender-signed-session-terminal", "shareInstanceB64": b64(f.shareInstance),
			"protocolSessionIdB64": b64(protocolSessionID), "laneId": laneID, "laneEpoch": uint32(0), "sequence": "2",
			"trafficKeyB64": b64(s2r), "semanticBodyCborB64": b64(terminalUnsignedBytes),
			"plaintextB64": b64(terminalPlain), "nonceB64": b64(envelopeNonce), "aadB64": b64(envelopeAAD), "envelopeB64": b64(envelope),
		},
	}
}

func sealEnvelope(t *testing.T, key, shareInstance, protocolSessionID []byte, laneID, epoch uint32, direction byte, sequence uint64, nonce, plain []byte) ([]byte, []byte) {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	ctLen := uint32(len(plain) + aead.Overhead())
	header := make([]byte, 16)
	header[0], header[1] = sessionWireVersion, direction
	binary.BigEndian.PutUint64(header[4:12], sequence)
	binary.BigEndian.PutUint32(header[12:16], ctLen)
	aad := operationAAD(shareInstance, protocolSessionID, laneID, epoch, direction, sequence, ctLen)
	ciphertext := aead.Seal(nil, nonce, plain, aad)
	return slices.Concat(header, nonce, ciphertext), aad
}

func fragmentCases(f *fixture, block []byte) []any {
	return []any{singleFragmentCase(f, block), maximumFragmentCase(f)}
}

func singleFragmentCase(f *fixture, block []byte) any {
	recordID := first(hash(block), 16)
	fragment := encodeSingleFragment(f.operationID, recordID, block)
	return map[string]any{
		"name": "single-fragment-block-record", "operationId": fmt.Sprint(f.operationID), "recordIdB64": b64(recordID),
		"fragmentIndex": uint32(0), "fragmentCount": uint32(1), "totalLength": fmt.Sprint(len(block)),
		"payloadLength": fmt.Sprint(len(block)), "fragmentPlaintextB64": b64(fragment),
		"maxFrameBytes": maxFrameBytes, "maxOperationPlaintextBytes": maxOperationPlaintext,
		"maxFragmentPayloadBytes": maxFragmentPayload, "maxBlockRecordBytes": maxBlockRecordBytes,
		"fragmentTimeoutSeconds": fragmentTimeoutSeconds,
		"mutationsRejected":      []string{"operation-id", "record-id", "index", "count", "total-length", "payload-length", "last-flag", "conflicting-duplicate"},
	}
}

func maximumFragmentCase(f *fixture) any {
	record := make([]byte, maxBlockRecordBytes)
	for index := range record {
		record[index] = byte(index*31 + 7)
	}
	recordID := first(hash(record), 16)
	count := (len(record) + maxFragmentPayload - 1) / maxFragmentPayload
	digests := make([]string, 0, count)
	var firstFragment, lastFragment []byte
	for index := range count {
		start := index * maxFragmentPayload
		end := min(start+maxFragmentPayload, len(record))
		header := make([]byte, 44)
		header[0], header[1] = 1, 8
		if index == count-1 {
			header[2] = 1
		}
		binary.BigEndian.PutUint64(header[4:12], f.operationID)
		copy(header[12:28], recordID)
		binary.BigEndian.PutUint32(header[28:32], uint32(index))
		binary.BigEndian.PutUint32(header[32:36], uint32(count))
		binary.BigEndian.PutUint32(header[36:40], uint32(len(record)))
		binary.BigEndian.PutUint32(header[40:44], uint32(end-start))
		fragment := slices.Concat(header, record[start:end])
		digests = append(digests, b64(hash(fragment)))
		if index == 0 {
			firstFragment = slices.Clone(fragment)
		}
		if index == count-1 {
			lastFragment = slices.Clone(fragment)
		}
	}
	return map[string]any{
		"name": "maximum-block-record-fragmentation", "operationId": fmt.Sprint(f.operationID),
		"recordPattern": "byte((index*31+7)&255)", "recordLength": fmt.Sprint(len(record)),
		"recordDigestB64": b64(hash(record)), "recordIdB64": b64(recordID), "fragmentCount": uint32(count),
		"fragmentDigestsB64": digests, "firstFragmentB64": b64(firstFragment), "lastFragmentB64": b64(lastFragment),
		"firstPayloadLength": fmt.Sprint(maxFragmentPayload), "lastPayloadLength": fmt.Sprint(len(lastFragment) - 44),
		"maxFrameBytes": maxFrameBytes, "maxOperationPlaintextBytes": maxOperationPlaintext,
		"maxFragmentPayloadBytes": maxFragmentPayload, "maxBlockRecordBytes": maxBlockRecordBytes,
	}
}
