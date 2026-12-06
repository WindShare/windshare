package sendersession

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	"github.com/windshare/windshare/core/session/contentflow"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestRootCatalogPreloadStateMutualExclusivityAndZeroValue(t *testing.T) {
	var zero RootCatalogPreloadState
	if zero.Present() {
		t.Fatal("zero state unexpectedly reported Present() == true")
	}
	if _, ok := zero.Preload(); ok {
		t.Fatal("zero state unexpectedly returned a preload payload")
	}
	reason, omitted := zero.Omission()
	if !omitted || reason != RootCatalogPreloadUnavailable {
		t.Fatalf("zero state omission = (%v, %v), want (unavailable, true)", reason, omitted)
	}

	raw := []byte("canonical-root-page")
	want := append([]byte(nil), raw...)
	ready, err := RootCatalogPreloadReady(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Mutating the caller's input slice or returned bytes must not alter state.
	raw[0] ^= 0xff
	if !ready.Present() {
		t.Fatal("ready state reported Present() == false")
	}
	if gotReason, gotOmitted := ready.Omission(); gotOmitted || gotReason != 0 {
		t.Fatalf("ready state omission = (%v, %v), want (0, false)", gotReason, gotOmitted)
	}
	gotPreload, ok := ready.Preload()
	if !ok || !bytes.Equal(gotPreload.Bytes(), want) {
		t.Fatalf("ready.Preload() = (%q, %v), want (%q, true)", gotPreload.Bytes(), ok, want)
	}
	returned := gotPreload.Bytes()
	returned[0] ^= 0xff
	if again, ok := ready.Preload(); !ok || !bytes.Equal(again.Bytes(), want) {
		t.Fatalf("mutating returned bytes corrupted state: (%q, %v)", again.Bytes(), ok)
	}

	maxRaw := bytes.Repeat([]byte{0x5a}, protocolsession.MaxHandshakeRootPreloadBytes)
	maxReady, err := RootCatalogPreloadReady(maxRaw)
	if err != nil || !maxReady.Present() {
		t.Fatalf("RootCatalogPreloadReady(16KiB) = (present=%v, err=%v), want (true, nil)", maxReady.Present(), err)
	}

	for _, tc := range []struct {
		reason RootCatalogPreloadOmission
		want   sessionobs.HandshakeRootPreloadOmissionReason
	}{
		{RootCatalogPreloadUnavailable, sessionobs.HandshakeRootPreloadOmissionUnavailable},
		{RootCatalogPreloadMultiPage, sessionobs.HandshakeRootPreloadOmissionMultiPage},
		{RootCatalogPreloadExceedsLimit, sessionobs.HandshakeRootPreloadOmissionExceedsLimit},
	} {
		state, err := RootCatalogPreloadOmitted(tc.reason)
		if err != nil {
			t.Fatalf("RootCatalogPreloadOmitted(%v) err = %v", tc.reason, err)
		}
		gotReason, gotOmitted := state.Omission()
		if state.Present() || !gotOmitted || gotReason != tc.reason {
			t.Fatalf("omitted state(%v) = (present=%v, reason=%v, omitted=%v)",
				tc.reason, state.Present(), gotReason, gotOmitted)
		}
		if gotObs := gotReason.observationReason(); gotObs != tc.want {
			t.Fatalf("observationReason(%v) = %v, want %v", tc.reason, gotObs, tc.want)
		}
	}

	for name, badPayload := range map[string][]byte{
		"nil":       nil,
		"empty":     {},
		"oversized": make([]byte, protocolsession.MaxHandshakeRootPreloadBytes+1),
	} {
		if _, err := RootCatalogPreloadReady(badPayload); !errors.Is(err, session.ErrRuntimeConfig) {
			t.Fatalf("RootCatalogPreloadReady(%s) err = %v, want ErrRuntimeConfig", name, err)
		}
	}
	for _, invalid := range []RootCatalogPreloadOmission{0, RootCatalogPreloadOmission(99)} {
		if invalid.Valid() {
			t.Fatalf("RootCatalogPreloadOmission(%d).Valid() = true, want false", invalid)
		}
		if _, err := RootCatalogPreloadOmitted(invalid); !errors.Is(err, session.ErrRuntimeConfig) {
			t.Fatalf("RootCatalogPreloadOmitted(%d) err = %v, want ErrRuntimeConfig", invalid, err)
		}
	}
}

func TestFactoryStopLeavesCallerRootCatalogPreloadStateIntact(t *testing.T) {
	share, err := catalog.ShareInstanceFromBytes(bytes.Repeat([]byte{0x11}, catalog.IdentityBytes))
	if err != nil {
		t.Fatal(err)
	}
	_, privateKey, err := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{0x22}, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	ready, err := RootCatalogPreloadReady([]byte("root-page"))
	if err != nil {
		t.Fatal(err)
	}
	factory, err := NewFactory(FactoryConfig{
		ShareInstance:      share,
		SessionAuthKey:     bytes.Repeat([]byte{0x33}, protocolsession.SessionAuthKeyBytes),
		SenderPrivateKey:   privateKey,
		RootCatalogPreload: ready,
		Catalog: CatalogFactoryFunc(func() (*catalogflow.AddressedSenderService, error) {
			return nil, session.ErrRuntimeConfig
		}),
		Content: ContentFactoryFunc(func(protocolsession.ProtocolSessionID) (*contentflow.SenderService, error) {
			return nil, session.ErrRuntimeConfig
		}),
		Peers: PeerHandlerFactoryFunc(func(PeerSession) (PeerHandler, error) {
			return nil, session.ErrRuntimeConfig
		}),
		TerminalConnectivity: TerminalConnectivityFuncs{
			CleanupFunc: func(context.Context) error { return nil },
		},
	})
	if err != nil {
		t.Fatalf("NewFactory(ready) err = %v", err)
	}
	if err := factory.Stop(context.Background(), "done"); err != nil {
		t.Fatalf("factory.Stop err = %v", err)
	}
	if got, ok := ready.Preload(); !ok || !bytes.Equal(got.Bytes(), []byte("root-page")) {
		t.Fatalf("caller preload state altered by factory.Stop: (%q, %v)", got.Bytes(), ok)
	}
	if factory.rootCatalogPreload.Present() {
		t.Fatal("factory.Stop did not release retained rootCatalogPreload reference")
	}
}
