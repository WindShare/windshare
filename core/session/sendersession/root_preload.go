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
// Values are immutable once constructed and safe to copy across owners. The
// zero value represents RootCatalogPreloadUnavailable so callers that do not
// prepare a preload keep zero-value FactoryConfig defaults.
type RootCatalogPreloadState struct {
	preload  protocolsession.PreloadedRootCatalog
	omission RootCatalogPreloadOmission
}

// RootCatalogPreloadReady constructs a ready preload state backed by an owned
// immutable copy of payload.
func RootCatalogPreloadReady(payload []byte) (RootCatalogPreloadState, error) {
	preload, err := protocolsession.NewPreloadedRootCatalog(payload)
	if err != nil {
		return RootCatalogPreloadState{}, session.ErrRuntimeConfig
	}
	return RootCatalogPreloadState{preload: preload}, nil
}

// RootCatalogPreloadOmitted constructs an omitted preload state carrying a
// closed sender-side preparation reason.
func RootCatalogPreloadOmitted(reason RootCatalogPreloadOmission) (RootCatalogPreloadState, error) {
	if !reason.Valid() {
		return RootCatalogPreloadState{}, session.ErrRuntimeConfig
	}
	return RootCatalogPreloadState{omission: reason}, nil
}

func (state RootCatalogPreloadState) Present() bool {
	return state.preload.Present()
}

// Preload returns the immutable preloaded synthetic root page when ready, or
// false when omitted.
func (state RootCatalogPreloadState) Preload() (protocolsession.PreloadedRootCatalog, bool) {
	return state.preload, state.preload.Present()
}

// Omission returns the sender-side preparation omission reason when no preload
// is present. The zero value reports RootCatalogPreloadUnavailable.
func (state RootCatalogPreloadState) Omission() (RootCatalogPreloadOmission, bool) {
	if state.preload.Present() {
		return 0, false
	}
	if state.omission == 0 {
		return RootCatalogPreloadUnavailable, true
	}
	return state.omission, true
}
