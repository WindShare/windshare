package engine

import (
	"errors"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/networkruntime"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

// RelayAuthorization reports an official relay's admission wait before dialing
// or its startup exclusion when it cannot join an anonymous share. Keeping
// admission distinct from RelayRecovery prevents startup authorization states
// from mimicking transport reconnect recovery.
type RelayAuthorization struct {
	Origin        RelayOrigin
	Attempt       uint32
	State         serviceauthority.AdmissionState
	Terminal      bool
	Failure       *Failure
	ShareInstance [16]byte
}

func (RelayAuthorization) EngineEvent() {}

func (e RelayAuthorization) DiagnosticRecord() diagnostics.Record {
	fields := diagnostics.Fields{
		"relay_origin": e.Origin.diagnosticValue(),
		"attempt":      diagnostics.Number(float64(e.Attempt)),
		"state":        diagnostics.Text(e.State.Name()),
		"terminal":     diagnostics.Bool(e.Terminal),
	}
	if e.ShareInstance != ([16]byte{}) {
		fields["share_instance"] = diagnostics.Identity(e.ShareInstance[:])
	}
	if e.Failure != nil && e.Failure.Valid() {
		fields["failure"] = e.Failure.DiagnosticValue()
	}
	return diagnostics.New("relay_authorization", fields)
}

type ShareAuthorizationKind string

const (
	ShareSelfHostedAuthorization ShareAuthorizationKind = "self_hosted"
	ShareOfficialAuthorization   ShareAuthorizationKind = "official"
)

type ShareAuthorization struct {
	Kind     ShareAuthorizationKind `json:"kind"`
	RelayURL string                 `json:"relay_url,omitempty"`
}

func shareAuthorization(err error, selection networkruntime.Selection) *ShareAuthorization {
	denied := make(map[string]bool)
	collectDeniedRegistrations(err, denied)
	// Prefer an explicit relay's device approval. Account provisioning is an
	// independent official-network workflow, never self-hosted enrollment.
	for _, candidate := range selection.Plan.Configured {
		if denied[candidate.URL] {
			return &ShareAuthorization{Kind: ShareSelfHostedAuthorization, RelayURL: candidate.URL}
		}
	}
	for _, candidate := range selection.Plan.DirectoryCandidates() {
		if denied[candidate.URL] {
			return &ShareAuthorization{Kind: ShareOfficialAuthorization}
		}
	}
	return nil
}

//nolint:errorlint // Walk every tree node; errors.As would discard sibling registration failures.
func collectDeniedRegistrations(err error, denied map[string]bool) {
	if failure, ok := err.(*relayset.RegistrationFailure); ok {
		if registrationDenied(failure.Cause) {
			denied[failure.URL] = true
		}
		return
	}
	switch failure := err.(type) {
	case interface{ Unwrap() []error }:
		for _, cause := range failure.Unwrap() {
			collectDeniedRegistrations(cause, denied)
		}
	case interface{ Unwrap() error }:
		collectDeniedRegistrations(failure.Unwrap(), denied)
	}
}

func registrationDenied(cause error) bool {
	if rejection, ok := errors.AsType[*relayv2.RelayError](cause); ok && rejection.Code == v2.ErrorAccessDenied {
		return true
	}
	if auth, ok := errors.AsType[*relayset.AuthorizationError](cause); ok &&
		(auth.State == relayset.AuthorizationDenied || auth.State == relayset.AuthorizationAnonymousDisallowed) {
		return true
	}
	return false
}

// IsAnonymousShareDisallowed reports whether a startup failure resulted from
// official relays rejecting anonymous admission rather than an account denial.
func IsAnonymousShareDisallowed(cause error) bool {
	var anonDisallowed, denied bool
	collectAnonymousDisallowed(cause, &anonDisallowed, &denied)
	return anonDisallowed && !denied
}

//nolint:errorlint // Walk every joined branch so sibling registration failures do not mask each other.
func collectAnonymousDisallowed(err error, anonDisallowed, denied *bool) {
	if auth, ok := err.(*relayset.AuthorizationError); ok {
		switch auth.State {
		case relayset.AuthorizationAnonymousDisallowed:
			*anonDisallowed = true
		case relayset.AuthorizationDenied:
			*denied = true
		}
		return
	}
	switch failure := err.(type) {
	case interface{ Unwrap() []error }:
		for _, cause := range failure.Unwrap() {
			collectAnonymousDisallowed(cause, anonDisallowed, denied)
		}
	case interface{ Unwrap() error }:
		collectAnonymousDisallowed(failure.Unwrap(), anonDisallowed, denied)
	}
}
