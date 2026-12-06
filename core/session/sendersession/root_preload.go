package sendersession

import (
	"strconv"

	"github.com/windshare/windshare/core/session"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
)

// RootCatalogPreloadOmission classifies why the sender prepared no handshake
// synthetic-root preload before accepting sessions. Zero is reserved as unset
// so an uninitialized value cannot be mistaken for an explicit omission reason
// and cannot collide with the ready state's empty omission field.
type RootCatalogPreloadOmission uint8

const (
	RootCatalogPreloadUnavailable RootCatalogPreloadOmission = iota + 1
	RootCatalogPreloadMultiPage
	RootCatalogPreloadExceedsLimit
)

func (reason RootCatalogPreloadOmission) Valid() bool {
	switch reason {
	case RootCatalogPreloadUnavailable,
		RootCatalogPreloadMultiPage,
		RootCatalogPreloadExceedsLimit:
		return true
	default:
		return false
	}
}

func (reason RootCatalogPreloadOmission) String() string {
	switch reason {
	case RootCatalogPreloadUnavailable:
		return "unavailable"
	case RootCatalogPreloadMultiPage:
		return "multi_page"
	case RootCatalogPreloadExceedsLimit:
		return "exceeds_limit"
	default:
		return "unknown_" + strconv.FormatUint(uint64(reason), 10)
	}
}

func (reason RootCatalogPreloadOmission) observationReason() sessionobs.HandshakeRootPreloadOmissionReason {
	switch reason {
	case RootCatalogPreloadMultiPage:
		return sessionobs.HandshakeRootPreloadOmissionMultiPage
	case RootCatalogPreloadExceedsLimit:
		return sessionobs.HandshakeRootPreloadOmissionExceedsLimit
	default:
		return sessionobs.HandshakeRootPreloadOmissionUnavailable
	}
}

// RootCatalogPreloadState is the sender's mutually exclusive handshake root
// preload disposition prepared before accepting sessions: either a canonical
// single-page synthetic-root payload is ready to seal into ServerHello, or
// preload is omitted for a closed sender-side preparation reason.
//
// The zero value is valid and represents RootCatalogPreloadUnavailable so
// callers that do not prepare a preload keep zero-value FactoryConfig defaults.
type RootCatalogPreloadState struct {
	preload  protocolsession.PreloadedRootCatalog
	omission RootCatalogPreloadOmission
}

// RootCatalogPreloadReady constructs a ready preload state backed by an owned
// defensive copy of preload.
func RootCatalogPreloadReady(preload protocolsession.PreloadedRootCatalog) (RootCatalogPreloadState, error) {
	if !preload.Present() || preload.Len() > protocolsession.MaxHandshakeRootPreloadBytes {
		return RootCatalogPreloadState{}, session.ErrRuntimeConfig
	}
	cloned, err := protocolsession.NewPreloadedRootCatalog(preload.Bytes())
	if err != nil {
		return RootCatalogPreloadState{}, session.ErrRuntimeConfig
	}
	return RootCatalogPreloadState{preload: cloned}, nil
}

// RootCatalogPreloadOmitted constructs an omitted preload state carrying a
// closed sender-side preparation reason.
func RootCatalogPreloadOmitted(reason RootCatalogPreloadOmission) (RootCatalogPreloadState, error) {
	if !reason.Valid() {
		return RootCatalogPreloadState{}, session.ErrRuntimeConfig
	}
	return RootCatalogPreloadState{omission: reason}, nil
}

func (state RootCatalogPreloadState) Valid() bool {
	if state.preload.Present() {
		return state.omission == 0 && state.preload.Len() <= protocolsession.MaxHandshakeRootPreloadBytes
	}
	return state.omission == 0 || state.omission.Valid()
}

func (state RootCatalogPreloadState) Present() bool {
	return state.Valid() && state.preload.Present()
}

// Preload returns an owned copy of the preloaded synthetic root page when
// ready, or false when omitted or invalid.
func (state RootCatalogPreloadState) Preload() (protocolsession.PreloadedRootCatalog, bool) {
	if !state.Present() {
		return protocolsession.PreloadedRootCatalog{}, false
	}
	cloned, err := protocolsession.NewPreloadedRootCatalog(state.preload.Bytes())
	if err != nil {
		return protocolsession.PreloadedRootCatalog{}, false
	}
	return cloned, true
}

// Omission returns the sender-side preparation omission reason when no preload
// is present. The zero value reports RootCatalogPreloadUnavailable.
func (state RootCatalogPreloadState) Omission() (RootCatalogPreloadOmission, bool) {
	if !state.Valid() || state.preload.Present() {
		return 0, false
	}
	if state.omission == 0 {
		return RootCatalogPreloadUnavailable, true
	}
	return state.omission, true
}

func (state *RootCatalogPreloadState) Destroy() {
	if state == nil {
		return
	}
	state.preload.Destroy()
	state.omission = 0
}

func (state RootCatalogPreloadState) clone() (RootCatalogPreloadState, error) {
	if !state.Valid() {
		return RootCatalogPreloadState{}, session.ErrRuntimeConfig
	}
	if state.preload.Present() {
		return RootCatalogPreloadReady(state.preload)
	}
	reason, _ := state.Omission()
	return RootCatalogPreloadOmitted(reason)
}
