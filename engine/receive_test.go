package engine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/senderobject"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type admissionOutput struct{}

func (admissionOutput) PrepareDestination(context.Context) error {
	return nil
}

func (admissionOutput) SelectOperation(context.Context, transfer.SelectionSpec, receivecontract.OperationSelection) (OutputLookup, error) {
	return OutputLookup{}, errors.New("admission output cannot reopen")
}

func (admissionOutput) DiscardMatching(context.Context, transfer.RecoveryMatch, func(transfer.CheckpointDiscard)) error {
	return nil
}

func (admissionOutput) Close() error { return nil }

func TestInvalidExplicitRelayIsAnInvalidCapabilityAtAdmission(t *testing.T) {
	capability, err := link.NewSenderAuthenticated(make([]byte, link.ReadSecretBytes),
		make(ed25519.PublicKey, ed25519.PublicKeySize), []string{"https://127.1"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := capability.URL("https://app.example")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ResolveReceiveLink(ReceiveLinkInput{URL: raw})
	if err != nil {
		t.Fatal(err)
	}
	application := newTestEngine(t, Config{})
	_, downloadErr := application.StartReceive(t.Context(), ReceiveRequest{Capability: parsed})
	_, browseErr := application.OpenReceiveSession(t.Context(), ReceiveSessionRequest{Capability: parsed})
	for _, cause := range []error{downloadErr, browseErr} {
		failure, ok := DescribeFailure(cause)
		if !ok || failure.Code != FailureCapabilityInvalid || !errors.Is(cause, networkendpoint.ErrInvalid) {
			t.Errorf("failure=%+v cause=%v, want invalid capability with endpoint cause", failure, cause)
		}
	}
}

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
	for _, relays := range [][]string{
		{"https://relay.example"},
		{"https://relay-a.example", "https://relay-b.example"},
	} {
		t.Run(relays[0], func(t *testing.T) {
			capability, descriptor := mismatchedDescriptorFixture(t, relays)
			var closed atomic.Int32
			application := newTestEngine(t, Config{Receive: ReceiveDependencies{
				ReceiverDial: func(context.Context, ReceiveDialRequest) (ReceiveConnection, error) {
					return &countingFacadeReceiveConnection{descriptor: descriptor, closed: &closed}, nil
				},
			}})
			current, err := application.StartReceive(t.Context(), ReceiveRequest{
				Capability:   capability,
				Connectivity: ConnectivityRelayOnly,
				Output:       OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) { return admissionOutput{}, nil }),
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := current.Wait(t.Context())
			described, _ := DescribeFailure(result.Err)
			if err != nil || result.Outcome != OutcomeFailed || result.FailureClass != FailureUsage ||
				result.Value.Recovery.Reason != ReceiveRecoveryInvalidRequest ||
				described.Code != FailureCapabilityInvalid || int(closed.Load()) != len(relays) {
				t.Fatalf("key mismatch outcome=%v class=%v recovery=%+v failure=%+v wait=%v closed=%d",
					result.Outcome, result.FailureClass, result.Value.Recovery, described, err, closed.Load())
			}
		})
	}
}

// Mixed multi-relay failures (one descriptor AEAD failure alongside a relay
// denial or outage) must keep FailureClass, RecoveryReason, and FailureCode on
// the network path rather than splitting usage exit code from a network error.
func TestReceiveMixedRelayDescriptorAuthKeepsNetworkClassAndCodeAligned(t *testing.T) {
	const authRelay = "https://auth.example"
	const siblingRelay = "https://sibling.example"

	t.Run("mixed with terminal relay denial", func(t *testing.T) {
		capability, descriptor := mismatchedDescriptorFixture(t, []string{authRelay, siblingRelay})
		application := newTestEngine(t, Config{Receive: ReceiveDependencies{
			ReceiverDial: func(_ context.Context, req ReceiveDialRequest) (ReceiveConnection, error) {
				if req.RelayBaseURL == authRelay {
					return &facadeReceiveConnection{descriptor: descriptor}, nil
				}
				return nil, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
			},
		}})
		current, err := application.StartReceive(t.Context(), ReceiveRequest{
			Capability:   capability,
			Connectivity: ConnectivityRelayOnly,
			Output:       OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) { return admissionOutput{}, nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := current.Wait(t.Context())
		described, _ := DescribeFailure(result.Err)
		if err != nil || result.Outcome != OutcomeFailed || result.FailureClass != FailureNetwork ||
			result.Value.Recovery.Reason != ReceiveRecoveryTransferFailure ||
			described.Code != FailureRelayAccessDenied {
			t.Fatalf("mixed denial outcome=%v class=%v recovery=%+v failure=%+v wait=%v",
				result.Outcome, result.FailureClass, result.Value.Recovery, described, err)
		}
	})

	t.Run("mixed with relay dial outage expiring on wave zero", func(t *testing.T) {
		capability, descriptor := mismatchedDescriptorFixture(t, []string{authRelay, siblingRelay})
		clock := &fakeRecoveryClock{now: time.Unix(1, 0)}
		application := newTestEngine(t, Config{Receive: ReceiveDependencies{
			Recovery: ReceiveRecoverySettings{
				Clock:  clock,
				Jitter: func(delay time.Duration) time.Duration { return delay },
			},
			ReceiverDial: func(_ context.Context, req ReceiveDialRequest) (ReceiveConnection, error) {
				if req.RelayBaseURL == authRelay {
					return &facadeReceiveConnection{descriptor: descriptor}, nil
				}
				return nil, &relayv2.WebSocketDialError{}
			},
		}})
		// A 100ms window expires on the first retry sleep (250ms), so wave 0's
		// joined error tree containing both descriptor auth and dial errors
		// reaches connectGetReceiver directly.
		current, err := application.StartReceive(t.Context(), ReceiveRequest{
			Capability:   capability,
			Connectivity: ConnectivityRelayOnly,
			WaitTimeout:  100 * time.Millisecond,
			Output:       OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) { return admissionOutput{}, nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := current.Wait(t.Context())
		described, _ := DescribeFailure(result.Err)
		if err != nil || result.Outcome != OutcomeFailed || result.FailureClass != FailureNetwork ||
			result.Value.Recovery.Reason != ReceiveRecoveryTransferFailure ||
			described.Code != FailureRelayUnavailable {
			t.Fatalf("mixed outage outcome=%v class=%v recovery=%+v failure=%+v wait=%v",
				result.Outcome, result.FailureClass, result.Value.Recovery, described, err)
		}
	})
}

func mismatchedDescriptorFixture(t *testing.T, relays []string) (link.Link, []byte) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	capability, err := link.NewSenderAuthenticated(bytes.Repeat([]byte{1}, link.ReadSecretBytes), publicKey, relays)
	if err != nil {
		t.Fatal(err)
	}
	shareIDRaw, err := base64.RawURLEncoding.Strict().DecodeString(capability.ShareID)
	if err != nil {
		t.Fatal(err)
	}
	// Sealed under a different read secret for the same sender identity, as
	// when a receiver mistypes the read-secret half of a separate key.
	descriptor, err := senderobject.SealDescriptor(capability.PKHash, shareIDRaw, bytes.Repeat([]byte{9}, sha256.Size),
		privateKey, bytes.Repeat([]byte{3}, senderobject.NonceBytes), []byte("descriptor"))
	if err != nil {
		t.Fatal(err)
	}
	return capability, descriptor
}

type fakeRecoveryClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeRecoveryClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeRecoveryClock) Wait(ctx context.Context, delay time.Duration, _ <-chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(delay)
	c.mu.Unlock()
	return nil
}

type countingFacadeReceiveConnection struct {
	descriptor []byte
	closed     *atomic.Int32
}

func (connection *countingFacadeReceiveConnection) Descriptor() []byte { return connection.descriptor }
func (*countingFacadeReceiveConnection) Channel() protocolsession.FrameChannel {
	panic("unauthenticated channel used")
}
func (*countingFacadeReceiveConnection) Done() <-chan struct{} { return nil }
func (*countingFacadeReceiveConnection) Err() error            { return nil }
func (connection *countingFacadeReceiveConnection) Close() error {
	connection.closed.Add(1)
	return nil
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
