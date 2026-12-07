package receiversession

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"testing"
)

func TestReceiverHandshakeValidationUsesTerminalProtocolBoundary(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
	}{
		{"malformed", protocolsession.ErrServerHelloMalformed},
		{"wire_version", protocolsession.ErrUnsupportedVersion},
		{"key_agreement", protocolsession.ErrKeyAgreement},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newVerticalFixture(t)
			server, client := newMemoryChannelPair()
			defer server.Close()
			defer client.Close()
			served := make(chan error, 1)
			go func() {
				serve := func() error {
					encoded := <-server.Recv()
					if test.name == "malformed" {
						return server.Send(t.Context(), framechannel.Frame{1})
					}
					sender := fixture.senderConfig
					replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
					hello, err := replay.AcceptClientHello(encoded, sender.ShareInstance, sender.SessionAuthKey)
					if err != nil {
						return err
					}
					// Build a raw sender-signed ServerHello carrying an all-zero low-order
					// X25519 public key so ParseServerHello authenticates the signature and
					// X25519 agreement fails afterwards.
					clientDigest := sha256.Sum256(hello.Encoded())
					body := make([]byte, 0, protocolsession.ServerHelloBodySize)
					body = append(body, "WS2S"...)
					body = append(body, protocolsession.WireVersion)
					body = append(body, clientDigest[:]...)
					body = append(body, make([]byte, protocolsession.HandshakeNonceBytes)...)
					body = append(body, make([]byte, protocolsession.X25519KeyBytes)...)
					body = binary.BigEndian.AppendUint32(body, 1)
					body = binary.BigEndian.AppendUint32(body, 0)
					body = binary.BigEndian.AppendUint32(body, 0)
					bodyDigest := sha256.Sum256(body)
					sig := ed25519.Sign(sender.SenderPrivateKey, append([]byte("windshare/v2 server-hello\x00"), bodyDigest[:]...))
					payload := append(body, sig...)
					if test.name == "wire_version" {
						const wireVersionOffset = 4
						payload[wireVersionOffset]++
					}
					return server.Send(t.Context(), payload)
				}
				served <- serve()
			}()
			_, err := fixture.receiverFactory.Connect(t.Context(), client, transferlanes.RouteRelay)
			if serveErr := <-served; serveErr != nil {
				t.Fatal(serveErr)
			}
			var boundary *transferfault.BoundaryError
			if !errors.Is(err, test.cause) || !errors.As(err, &boundary) {
				t.Fatal(err)
			}
			if code, ok := boundary.Fault().SessionCode(); !ok || code != transferfault.SessionProtocol {
				t.Fatal(boundary.Fault())
			}
		})
	}
}

func TestReceiverIdentityRejectionPreservesProtocolFailureThroughCleanup(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
	defer sender.Close()
	defer receiver.Close()
	dependencies, err := receiver.TransferDependencies()
	if err != nil {
		t.Fatal(err)
	}
	identityFailure := errors.New("authenticated share descriptor changed")
	receiver.RejectShareIdentity(identityFailure)
	receiver.WaitClosed()
	if receiver.PathsExhausted() || !errors.Is(receiver.Err(), identityFailure) {
		t.Fatal(receiver.Err())
	}
	for _, operation := range []func() error{
		func() error { return dependencies.classifyAccess(context.Background(), context.Canceled) },
		func() error { return dependencies.classifySource(context.Background(), transfer.ErrBrokerClosed) },
		func() error {
			return dependencies.classifyCatalog(context.Background(), session.ErrRuntimeClosed)
		},
		func() error {
			return dependencies.classifySource(context.Background(), sessionTransportBoundaryError(transferlanes.ErrClosed))
		},
	} {
		err := operation()
		var boundary *transferfault.BoundaryError
		if !errors.Is(err, identityFailure) || !errors.As(err, &boundary) || boundary.Fault().Domain() != transferfault.DomainSession {
			t.Fatal(err)
		}
		code, ok := boundary.Fault().SessionCode()
		if !ok || code != transferfault.SessionProtocol {
			t.Fatal(boundary.Fault())
		}
	}
	local := sourceBoundaryError(transferfault.SourceRevisionChanged, content.ErrSourceDrift)
	if got := dependencies.classifySource(context.Background(), local); got != local {
		t.Fatal("file failure lost its scope", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := dependencies.classifySource(ctx, transfer.ErrBrokerClosed); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var absent *Runtime
	absent.RejectShareIdentity(identityFailure)
	(&Runtime{}).RejectShareIdentity(identityFailure)
	receiver.RejectShareIdentity(nil)
}
