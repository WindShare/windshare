package receiversession

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	"github.com/windshare/windshare/core/session/internal/sessioncore"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type objectVerifierFunc func(context.Context, catalog.ShareInstance, catalogflow.ListRequest, []byte) (catalogflow.VerifiedObject, error)

func (fn objectVerifierFunc) Verify(
	ctx context.Context,
	share catalog.ShareInstance,
	request catalogflow.ListRequest,
	payload []byte,
) (catalogflow.VerifiedObject, error) {
	return fn(ctx, share, request, payload)
}

func TestReceiverHandshakePostReceiveCancellationAbortsBeforeRuntimeAssembly(t *testing.T) {
	serveOneServerHello := func(
		t *testing.T,
		fixture *verticalFixture,
		serverCh framechannel.Channel,
		preload protocolsession.PreloadedRootCatalog,
	) <-chan struct {
		sessionID protocolsession.ProtocolSessionID
		err       error
	} {
		t.Helper()
		served := make(chan struct {
			sessionID protocolsession.ProtocolSessionID
			err       error
		}, 1)
		go func() {
			encoded := <-serverCh.Recv()
			sender := fixture.senderConfig
			replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
			clientHello, err := replay.AcceptClientHello(encoded, sender.ShareInstance, sender.SessionAuthKey)
			if err != nil {
				served <- struct {
					sessionID protocolsession.ProtocolSessionID
					err       error
				}{err: err}
				return
			}
			senderPriv, err := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x61}, protocolsession.X25519KeyBytes))
			if err != nil {
				served <- struct {
					sessionID protocolsession.ProtocolSessionID
					err       error
				}{err: err}
				return
			}
			serverHello, keys, err := protocolsession.SealServerHello(
				clientHello,
				make([]byte, protocolsession.HandshakeNonceBytes),
				senderPriv,
				1,
				sender.SenderPrivateKey,
				sender.SessionAuthKey,
				preload,
			)
			if err != nil {
				served <- struct {
					sessionID protocolsession.ProtocolSessionID
					err       error
				}{err: err}
				return
			}
			sessionID := keys.ProtocolSessionID()
			keys.Destroy()
			served <- struct {
				sessionID protocolsession.ProtocolSessionID
				err       error
			}{sessionID: sessionID, err: serverCh.Send(t.Context(), framechannel.Frame(serverHello.Encoded()))}
		}()
		return served
	}

	makeRootPreload := func(t *testing.T, fixture *verticalFixture, gen byte) protocolsession.PreloadedRootCatalog {
		t.Helper()
		entry, err := catalog.NewDirectoryEntry(fixture.directoryID, "folder", catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		_, payload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: fixture.share,
			DirectoryID:   fixture.syntheticRoot,
			Generation:    id16[catalog.DirectoryGeneration](gen),
			PageIndex:     0,
			PageCount:     1,
			Entries:       []catalog.Entry{entry},
		})
		if err != nil {
			t.Fatal(err)
		}
		preload, err := protocolsession.NewPreloadedRootCatalog(payload.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return preload
	}

	for _, tc := range []struct {
		name   string
		policy RootPreloadPolicy
	}{
		{name: "without_preload_opt_out", policy: RootPreloadOmit},
		{name: "without_preload_sender_omitted", policy: RootPreloadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVerticalFixture(t)
			close(fixture.scanGate)
			serverCh, clientCh := newMemoryChannelPair()
			defer serverCh.Close()
			defer clientCh.Close()

			served := serveOneServerHello(t, fixture, serverCh, protocolsession.PreloadedRootCatalog{})
			prod, cons, err := observationstream.New[sessionobs.ProtocolObservation](16)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			lease := &countedReceiverResourceLease{}
			var nowCalls atomic.Int32
			baseTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			receiverConfig := fixture.receiverConfig
			receiverConfig.RootPreloadPolicy = tc.policy
			receiverConfig.ProtocolObservations = prod
			receiverConfig.RuntimeResources = receiverResourceSourceFunc(func() (RuntimeResourceLease, error) {
				return lease, nil
			})
			receiverConfig.Now = func() time.Time {
				// 1st call records handshake start before ClientHello Send; 2nd call
				// runs immediately after ReceiveHandshake returns ServerHello.
				call := nowCalls.Add(1)
				if call == 2 {
					cancel()
				}
				return baseTime.Add(time.Duration(call) * time.Millisecond)
			}
			receiverFactory, err := NewFactory(receiverConfig)
			if err != nil {
				t.Fatal(err)
			}
			var runtimeAssembled atomic.Bool
			receiverFactory.requests = func(runtime *sessioncore.Runtime) requestClient {
				runtimeAssembled.Store(true)
				return sessioncore.NewRequests(runtime)
			}

			runtime, err := receiverFactory.Connect(ctx, clientCh, transferlanes.RouteRelay)
			if serveRes := <-served; serveRes.err != nil {
				t.Fatal(serveRes.err)
			}
			if runtime != nil {
				runtime.Close()
				t.Fatal("Connect returned a Runtime after post-ReceiveHandshake cancellation")
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Connect err = %v, want %v", err, context.Canceled)
			}
			if runtimeAssembled.Load() {
				t.Fatal("Connect entered Runtime assembly despite canceled handshake context")
			}
			if lease.releases.Load() != 1 {
				t.Fatalf("resource lease releases = %d, want 1", lease.releases.Load())
			}
			if events := drainHandshakePreloadObservations(prod, cons); len(events) != 0 {
				t.Fatalf("canceled handshake without preload emitted %d preload observations (%+v), want 0", len(events), events)
			}
		})
	}

	t.Run("factory_begin_close_without_preload", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		close(fixture.scanGate)
		serverCh, clientCh := newMemoryChannelPair()
		defer serverCh.Close()
		defer clientCh.Close()

		served := serveOneServerHello(t, fixture, serverCh, protocolsession.PreloadedRootCatalog{})
		prod, cons, err := observationstream.New[sessionobs.ProtocolObservation](16)
		if err != nil {
			t.Fatal(err)
		}
		lease := &countedReceiverResourceLease{}
		var receiverFactory *Factory
		var nowCalls atomic.Int32
		baseTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		receiverConfig := fixture.receiverConfig
		receiverConfig.RootPreloadPolicy = RootPreloadOmit
		receiverConfig.ProtocolObservations = prod
		receiverConfig.RuntimeResources = receiverResourceSourceFunc(func() (RuntimeResourceLease, error) {
			return lease, nil
		})
		receiverConfig.Now = func() time.Time {
			call := nowCalls.Add(1)
			if call == 2 {
				receiverFactory.BeginClose()
			}
			return baseTime.Add(time.Duration(call) * time.Millisecond)
		}
		receiverFactory, err = NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}
		var runtimeAssembled atomic.Bool
		receiverFactory.requests = func(runtime *sessioncore.Runtime) requestClient {
			runtimeAssembled.Store(true)
			return sessioncore.NewRequests(runtime)
		}

		runtime, err := receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
		if serveRes := <-served; serveRes.err != nil {
			t.Fatal(serveRes.err)
		}
		receiverFactory.WaitClosed()
		if runtime != nil {
			runtime.Close()
			t.Fatal("Connect returned a Runtime after Factory.BeginClose canceled admission")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Connect err = %v, want %v", err, context.Canceled)
		}
		if runtimeAssembled.Load() {
			t.Fatal("Connect entered Runtime assembly after Factory.BeginClose")
		}
		if lease.releases.Load() != 1 {
			t.Fatalf("resource lease releases = %d, want 1", lease.releases.Load())
		}
		if events := drainHandshakePreloadObservations(prod, cons); len(events) != 0 {
			t.Fatalf("factory-closed handshake without preload emitted %d preload observations, want 0", len(events))
		}
	})

	t.Run("with_preload_canceled_before_verify_skips_verifier_and_records_canceled", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		close(fixture.scanGate)
		preload := makeRootPreload(t, fixture, 31)
		serverCh, clientCh := newMemoryChannelPair()
		defer serverCh.Close()
		defer clientCh.Close()

		served := serveOneServerHello(t, fixture, serverCh, preload)
		prod, cons, err := observationstream.New[sessionobs.ProtocolObservation](16)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var nowCalls atomic.Int32
		var verifyCalls atomic.Int32
		baseTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		receiverConfig := fixture.receiverConfig
		receiverConfig.RootPreloadPolicy = RootPreloadRequest
		receiverConfig.ProtocolObservations = prod
		receiverConfig.CatalogVerifier = objectVerifierFunc(func(
			vctx context.Context,
			share catalog.ShareInstance,
			req catalogflow.ListRequest,
			payload []byte,
		) (catalogflow.VerifiedObject, error) {
			verifyCalls.Add(1)
			return fixture.receiverConfig.CatalogVerifier.Verify(vctx, share, req, payload)
		})
		receiverConfig.Now = func() time.Time {
			call := nowCalls.Add(1)
			if call == 2 {
				cancel()
			}
			return baseTime.Add(time.Duration(call) * time.Millisecond)
		}
		receiverFactory, err := NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}
		var runtimeAssembled atomic.Bool
		receiverFactory.requests = func(runtime *sessioncore.Runtime) requestClient {
			runtimeAssembled.Store(true)
			return sessioncore.NewRequests(runtime)
		}

		runtime, err := receiverFactory.Connect(ctx, clientCh, transferlanes.RouteRelay)
		serveRes := <-served
		if serveRes.err != nil {
			t.Fatal(serveRes.err)
		}
		if runtime != nil {
			runtime.Close()
			t.Fatal("Connect returned a Runtime after preload cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Connect err = %v, want %v", err, context.Canceled)
		}
		if verifyCalls.Load() != 0 {
			t.Fatalf("CatalogVerifier.Verify calls = %d, want 0", verifyCalls.Load())
		}
		if runtimeAssembled.Load() {
			t.Fatal("Connect entered Runtime assembly after preload cancellation")
		}
		events := drainHandshakePreloadObservations(prod, cons)
		if len(events) != 1 {
			t.Fatalf("preload observations = %d, want 1", len(events))
		}
		wantCiphertext := uint32(preload.Len() + protocolsession.HandshakeRootPreloadTagBytes)
		event := events[0]
		if event.Outcome != sessionobs.HandshakeRootPreloadRejected ||
			event.FailureReason != sessionobs.HandshakeRootPreloadFailureCanceled ||
			event.CiphertextBytes != wantCiphertext ||
			!event.ProtocolSession.Equal(serveRes.sessionID) ||
			event.Lane != (session.LaneIdentity{ID: 1, Epoch: 0}) {
			t.Fatalf("event = %+v, want rejected/canceled ciphertext=%d session=%x lane={1 0}", event, wantCiphertext, serveRes.sessionID)
		}
	})

	t.Run("with_preload_canceled_during_verify_returning_page_still_aborts_and_records_canceled", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		close(fixture.scanGate)
		preload := makeRootPreload(t, fixture, 32)
		serverCh, clientCh := newMemoryChannelPair()
		defer serverCh.Close()
		defer clientCh.Close()

		served := serveOneServerHello(t, fixture, serverCh, preload)
		prod, cons, err := observationstream.New[sessionobs.ProtocolObservation](16)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		receiverConfig := fixture.receiverConfig
		receiverConfig.RootPreloadPolicy = RootPreloadRequest
		receiverConfig.ProtocolObservations = prod
		receiverConfig.CatalogVerifier = objectVerifierFunc(func(
			vctx context.Context,
			share catalog.ShareInstance,
			req catalogflow.ListRequest,
			payload []byte,
		) (catalogflow.VerifiedObject, error) {
			verified, verifyErr := fixture.receiverConfig.CatalogVerifier.Verify(vctx, share, req, payload)
			// Simulate cancellation arriving after Verify succeeded and before
			// Runtime assembly begins.
			cancel()
			return verified, verifyErr
		})
		receiverFactory, err := NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}
		var runtimeAssembled atomic.Bool
		receiverFactory.requests = func(runtime *sessioncore.Runtime) requestClient {
			runtimeAssembled.Store(true)
			return sessioncore.NewRequests(runtime)
		}

		runtime, err := receiverFactory.Connect(ctx, clientCh, transferlanes.RouteRelay)
		serveRes := <-served
		if serveRes.err != nil {
			t.Fatal(serveRes.err)
		}
		if runtime != nil {
			runtime.Close()
			t.Fatal("Connect returned a Runtime after post-Verify cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Connect err = %v, want %v", err, context.Canceled)
		}
		if runtimeAssembled.Load() {
			t.Fatal("Connect entered Runtime assembly after post-Verify cancellation")
		}
		events := drainHandshakePreloadObservations(prod, cons)
		if len(events) != 1 {
			t.Fatalf("preload observations = %d, want 1", len(events))
		}
		wantCiphertext := uint32(preload.Len() + protocolsession.HandshakeRootPreloadTagBytes)
		event := events[0]
		if event.Outcome != sessionobs.HandshakeRootPreloadRejected ||
			event.FailureReason != sessionobs.HandshakeRootPreloadFailureCanceled ||
			event.CiphertextBytes != wantCiphertext ||
			!event.ProtocolSession.Equal(serveRes.sessionID) {
			t.Fatalf("event = %+v, want rejected/canceled ciphertext=%d session=%x", event, wantCiphertext, serveRes.sessionID)
		}
	})
}
