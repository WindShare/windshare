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
	if !zero.Valid() || zero.Present() {
		t.Fatalf("zero state = (valid=%v, present=%v), want (true, false)", zero.Valid(), zero.Present())
	}
	if _, ok := zero.Preload(); ok {
		t.Fatal("zero state unexpectedly returned a preload payload")
	}
	reason, omitted := zero.Omission()
	if !omitted || reason != RootCatalogPreloadUnavailable {
		t.Fatalf("zero state omission = (%v, %v), want (unavailable, true)", reason, omitted)
	}

	raw := []byte("canonical-root-page")
	preload, err := protocolsession.NewPreloadedRootCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := RootCatalogPreloadReady(preload)
	if err != nil {
		t.Fatal(err)
	}
	// Mutating or destroying the caller's preload must not corrupt the state.
	preload.Destroy()
	if !ready.Valid() || !ready.Present() {
		t.Fatalf("ready state = (valid=%v, present=%v), want (true, true)", ready.Valid(), ready.Present())
	}
	if gotReason, gotOmitted := ready.Omission(); gotOmitted || gotReason != 0 {
		t.Fatalf("ready state omission = (%v, %v), want (0, false)", gotReason, gotOmitted)
	}
	cloned, ok := ready.Preload()
	if !ok || !bytes.Equal(cloned.Bytes(), raw) {
		t.Fatalf("ready.Preload() = (%q, %v), want (%q, true)", cloned.Bytes(), ok, raw)
	}
	cloned.Destroy()
	if again, ok := ready.Preload(); !ok || !bytes.Equal(again.Bytes(), raw) {
		t.Fatalf("destroying returned preload mutated state: (%q, %v)", again.Bytes(), ok)
	}

	ready.Destroy()
	if !ready.Valid() || ready.Present() {
		t.Fatalf("destroyed state = (valid=%v, present=%v), want (true, false)", ready.Valid(), ready.Present())
	}
	if gotReason, gotOmitted := ready.Omission(); !gotOmitted || gotReason != RootCatalogPreloadUnavailable {
		t.Fatalf("destroyed state omission = (%v, %v), want (unavailable, true)", gotReason, gotOmitted)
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
		if !state.Valid() || state.Present() || !gotOmitted || gotReason != tc.reason {
			t.Fatalf("omitted state(%v) = (valid=%v, present=%v, reason=%v, omitted=%v)",
				tc.reason, state.Valid(), state.Present(), gotReason, gotOmitted)
		}
		if gotObs := gotReason.observationReason(); gotObs != tc.want {
			t.Fatalf("observationReason(%v) = %v, want %v", tc.reason, gotObs, tc.want)
		}
	}

	if _, err := RootCatalogPreloadReady(protocolsession.PreloadedRootCatalog{}); !errors.Is(err, session.ErrRuntimeConfig) {
		t.Fatalf("RootCatalogPreloadReady(empty) err = %v, want ErrRuntimeConfig", err)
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

func TestNewFactoryRejectsConflictingOrInvalidRootCatalogPreloadStateAndOwnsCopy(t *testing.T) {
	share, err := catalog.ShareInstanceFromBytes(bytes.Repeat([]byte{0x11}, catalog.IdentityBytes))
	if err != nil {
		t.Fatal(err)
	}
	_, privateKey, err := ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{0x22}, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	baseConfig := func(state RootCatalogPreloadState) FactoryConfig {
		return FactoryConfig{
			ShareInstance:      share,
			SessionAuthKey:     bytes.Repeat([]byte{0x33}, protocolsession.SessionAuthKeyBytes),
			SenderPrivateKey:   privateKey,
			RootCatalogPreload: state,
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
		}
	}

	preload, err := protocolsession.NewPreloadedRootCatalog([]byte("root-page"))
	if err != nil {
		t.Fatal(err)
	}

	for name, invalid := range map[string]RootCatalogPreloadState{
		"preload_and_unavailable":   {preload: preload, omission: RootCatalogPreloadUnavailable},
		"preload_and_multi_page":    {preload: preload, omission: RootCatalogPreloadMultiPage},
		"preload_and_exceeds_limit": {preload: preload, omission: RootCatalogPreloadExceedsLimit},
		"preload_and_unknown":       {preload: preload, omission: RootCatalogPreloadOmission(99)},
		"omitted_unknown_reason":    {omission: RootCatalogPreloadOmission(99)},
	} {
		t.Run(name, func(t *testing.T) {
			if invalid.Valid() || invalid.Present() {
				t.Fatalf("invalid state = (valid=%v, present=%v), want (false, false)", invalid.Valid(), invalid.Present())
			}
			if _, omitted := invalid.Omission(); omitted {
				t.Fatal("invalid state unexpectedly reported an omission reason")
			}
			if _, err := NewFactory(baseConfig(invalid)); !errors.Is(err, session.ErrRuntimeConfig) {
				t.Fatalf("NewFactory(%s) err = %v, want ErrRuntimeConfig", name, err)
			}
		})
	}

	ready, err := RootCatalogPreloadReady(preload)
	if err != nil {
		t.Fatal(err)
	}
	factory, err := NewFactory(baseConfig(ready))
	if err != nil {
		t.Fatalf("NewFactory(ready) err = %v", err)
	}
	if err := factory.Stop(context.Background(), "done"); err != nil {
		t.Fatalf("factory.Stop err = %v", err)
	}
	// Stopping the factory destroys only the factory's owned copy.
	if got, ok := ready.Preload(); !ok || !bytes.Equal(got.Bytes(), []byte("root-page")) {
		t.Fatalf("caller preload state corrupted by factory.Stop: (%q, %v)", got.Bytes(), ok)
	}
}
