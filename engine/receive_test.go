package engine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/senderobject"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
)

type admissionOutput struct{}

func (admissionOutput) BindDestination(context.Context) error {
	return nil
}

func (admissionOutput) SelectOperation(context.Context, transfer.SelectionSpec, receivecontract.OperationSelection) (OutputLookup, error) {
	return OutputLookup{}, errors.New("admission output cannot reopen")
}

func (admissionOutput) Close() error { return nil }

func TestReceiveOwnsCapabilityAtAdmission(t *testing.T) {
	const originalRelay = "ws://original.example:8080"
	capability, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{1}, link.ReadSecretBytes),
		ed25519.PublicKey(bytes.Repeat([]byte{2}, ed25519.PublicKeySize)),
		[]string{originalRelay},
	)
	if err != nil {
		t.Fatal(err)
	}
	outputEntered, releaseOutput := make(chan struct{}), make(chan struct{})
	dialed := make(chan string, 1)
	application := newTestEngine(t, Config{Receive: ReceiveDependencies{
		ReceiverDial: func(_ context.Context, config ReceiveDialRequest) (ReceiveConnection, error) {
			dialed <- config.RelayBaseURL
			return nil, relayset.ErrReceiverAuthentication
		},
	}})
	current, err := application.StartReceive(context.Background(), ReceiveRequest{
		Capability: capability, Connectivity: ConnectivityRelayOnly,
		Output: OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) {
			close(outputEntered)
			<-releaseOutput
			return admissionOutput{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	<-outputEntered
	capability.ReadSecret[0] ^= 0xff
	capability.PKHash[0] ^= 0xff
	capability.Relays[0] = "ws://modified.example:8080"
	close(releaseOutput)
	if _, err := current.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-dialed:
		if got != originalRelay {
			t.Fatalf("task used mutated caller relay %q", got)
		}
	default:
		t.Fatal("receiver did not reach injected dial")
	}
}

// A malformed descriptor exercises acquired-connection disposal with no socket or concrete relay object.
func TestReceiveRejectsAndClosesInjectedConnectionBeforeChannelUse(t *testing.T) {
	capability, err := link.NewSenderAuthenticated(bytes.Repeat([]byte{1}, link.ReadSecretBytes), ed25519.PublicKey(bytes.Repeat([]byte{2}, ed25519.PublicKeySize)), []string{"https://relay.example"})
	if err != nil {
		t.Fatal(err)
	}
	connection := &facadeReceiveConnection{}
	application := newTestEngine(t, Config{Receive: ReceiveDependencies{ReceiverDial: func(context.Context, ReceiveDialRequest) (ReceiveConnection, error) { return connection, nil }}})
	current, err := application.StartReceive(t.Context(), ReceiveRequest{Capability: capability, Connectivity: ConnectivityRelayOnly, Output: OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) { return admissionOutput{}, nil })})
	if err != nil {
		t.Fatal(err)
	}
	result, err := current.Wait(t.Context())
	described, ok := DescribeFailure(result.Err)
	if err != nil || result.Outcome != OutcomeFailed || !ok || !described.Valid() || !connection.closed.Load() {
		t.Fatalf("authentication failure=%+v wait=%v closed=%v", result, err, connection.closed.Load())
	}
}

// A separately typed key that keeps link syntax valid can only be rejected once
// the relay-served descriptor fails to open. That is a correctable request, so it
// must not read as a session or network failure that invites a retry.
func TestReceiveReportsDescriptorKeyMismatchAsInvalidCapability(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	capability, err := link.NewSenderAuthenticated(bytes.Repeat([]byte{1}, link.ReadSecretBytes), publicKey, []string{"https://relay.example"})
	if err != nil {
		t.Fatal(err)
	}
	shareIDRaw, err := base64.RawURLEncoding.Strict().DecodeString(capability.ShareID)
	if err != nil {
		t.Fatal(err)
	}
	// The sender sealed under a different read secret, as when the receiver
	// mistypes the key or pastes the key of another share by the same sender.
	descriptor, err := senderobject.SealDescriptor(capability.PKHash, shareIDRaw, bytes.Repeat([]byte{9}, sha256.Size),
		privateKey, bytes.Repeat([]byte{3}, senderobject.NonceBytes), []byte("descriptor"))
	if err != nil {
		t.Fatal(err)
	}
	connection := &facadeReceiveConnection{descriptor: descriptor}
	application := newTestEngine(t, Config{Receive: ReceiveDependencies{ReceiverDial: func(context.Context, ReceiveDialRequest) (ReceiveConnection, error) { return connection, nil }}})
	current, err := application.StartReceive(t.Context(), ReceiveRequest{Capability: capability, Connectivity: ConnectivityRelayOnly, Output: OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) { return admissionOutput{}, nil })})
	if err != nil {
		t.Fatal(err)
	}
	result, err := current.Wait(t.Context())
	described, _ := DescribeFailure(result.Err)
	if err != nil || result.Outcome != OutcomeFailed || result.FailureClass != FailureUsage ||
		described.Code != FailureCapabilityInvalid || !connection.closed.Load() {
		t.Fatalf("key mismatch outcome=%v class=%v failure=%+v wait=%v closed=%v",
			result.Outcome, result.FailureClass, described, err, connection.closed.Load())
	}
}

type facadeReceiveConnection struct {
	closed     atomic.Bool
	descriptor []byte
}

func (connection *facadeReceiveConnection) Descriptor() []byte {
	if connection.descriptor != nil {
		return connection.descriptor
	}
	return []byte("invalid descriptor")
}
func (*facadeReceiveConnection) Channel() protocolsession.FrameChannel {
	panic("unauthenticated channel used")
}
func (*facadeReceiveConnection) Done() <-chan struct{}   { return nil }
func (*facadeReceiveConnection) Err() error              { return nil }
func (connection *facadeReceiveConnection) Close() error { connection.closed.Store(true); return nil }
