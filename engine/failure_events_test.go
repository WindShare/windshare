package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/networkruntime"
	"github.com/windshare/windshare/engine/internal/receive"
	"github.com/windshare/windshare/engine/internal/share"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/output"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
	wsrtc "github.com/windshare/windshare/transport/webrtc"
)

func TestDescribeFailureCoversDomainCategoriesAndContext(t *testing.T) {
	if f, ok := DescribeFailure(nil); ok || f.Valid() {
		t.Fatalf("nil error classified as %+v", f)
	}
	faultCheckpoint, _ := transferfault.NewCheckpoint(transferfault.ScopeOutputPause, transferfault.CheckpointStateIO)
	sealedOutput, _ := output.SealFailure(errors.New("disk"), output.FailureDiagnostic{Stage: output.FailureCheckpoint, Fault: faultCheckpoint})
	sealedCloseNoFault, _ := output.SealFailure(errors.New("close handle failed"), output.FailureDiagnostic{Stage: output.FailureClose})
	sealedBusyNoFault, _ := output.SealFailure(errors.Join(output.ErrBusy, errors.New("lock held")), output.FailureDiagnostic{Stage: output.FailureOpen})
	faultDrift, _ := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	faultCatalogStale, _ := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogDirectoryStale)
	faultBusy, _ := transferfault.NewOutput(transferfault.ScopeFileLocal, transferfault.OutputFileAlreadyActive)
	faultCat, _ := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogUnavailable)
	faultSess, _ := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	faultCkBusy, _ := transferfault.NewCheckpoint(transferfault.ScopeOutputPause, transferfault.CheckpointBusy)
	hint, _ := networkendpoint.WebSocketBaseHint("wss://relay.example/ws")

	cases := []struct {
		name string
		err  error
		want FailureCode
	}{
		{"selection missing", &catalog.SelectionError{Label: "a.txt", Cause: &catalog.SourceError{Failure: catalog.SourceFailureMissing}}, FailureSourceMissing},
		{"source access", &catalog.SourceError{Failure: catalog.SourceFailureAccessDenied}, FailureSourceAccessDenied},
		{"source unsupported", &catalog.SourceError{Failure: catalog.SourceFailureUnsupported}, FailureSourceUnsupported},
		{"source cloud placeholder", &catalog.SelectionError{Label: "cloud.docx", Cause: &catalog.SourceError{Failure: catalog.SourceFailureCloudPlaceholder}}, FailureSourceCloudPlaceholder},
		{"source stale", &catalog.SourceError{Failure: catalog.SourceFailureStale}, FailureSourceChanged},
		{"source unavailable", &catalog.SourceError{Failure: catalog.SourceFailureUnavailable}, FailureSourceUnavailable},
		{"source invalid name", &catalog.SelectionError{Label: "notes\u200b.txt", Cause: &catalog.InvalidNameError{Reason: catalog.InvalidNameControlOrFormat, Character: '\u200b', HasCharacter: true}}, FailureSourceInvalidName},
		{"source filesystem root", &catalog.SelectionError{Label: "/", Cause: catalog.ErrFilesystemRootSelection}, FailureSourceFilesystemRoot},
		{"selection collision", &catalog.SelectionNameCollisionError{FirstLabel: "a", SecondLabel: "A"}, FailureSelectionCollision},
		{"receive fault", receive.Failure{Fault: faultDrift}, FailureSourceChanged},
		{"receive canceled", receive.Failure{Interruption: transfer.TransferInterruptionCanceled}, FailureCanceled},
		{"receive deadline", receive.Failure{Interruption: transfer.TransferInterruptionDeadline}, FailureDeadline},
		{"receive local missing", receive.Failure{Local: receive.LocalSelectionMissing}, FailureSelectionMissing},
		{"receive local omitted", receive.Failure{Local: receive.LocalSourceOmitted}, FailureSourceOmitted},
		{"receive local revision", receive.Failure{Local: receive.LocalRevisionConflict}, FailureCheckpointRevisionConflict},
		{"receive local checkpoint", receive.Failure{Local: receive.LocalCheckpointInvalid}, FailureCheckpointInvalid},
		{"receive local unknown", receive.Failure{Local: receive.LocalOwnedObjectUnknown}, FailureOwnedObjectUnknown},
		{"receive local collision", receive.Failure{Local: receive.LocalDestinationCollision}, FailureDestinationCollision},
		{"receive code", receive.Failure{Code: receive.FailureOutputOperationAlreadyRunning}, FailureOutputOperationAlreadyRunning},
		{"receive capability invalid", receive.Failure{Code: receive.FailureCapabilityInvalid}, FailureCapabilityInvalid},
		{"receive wrapped", receive.Failure{Cause: context.DeadlineExceeded}, FailureDeadline},
		{"sealed output", sealedOutput, FailureCheckpointFailed},
		{"sealed close without fault", sealedCloseNoFault, FailureOutputFailed},
		{"sealed busy without fault", sealedBusyNoFault, FailureOutputBusy},
		{"route 404", &relayv2.WebSocketRouteError{BaseHint: hint}, FailureRelayRouteNotFound},
		{"relay rejected", &relayv2.RelayError{Code: v2.ErrorInvalidProof}, FailureRelayRejected},
		{"relay not found", &relayv2.RelayError{Code: v2.ErrorNotFound}, FailureRelayNotFound},
		{"relay share not ready", &relayv2.RelayError{Code: v2.ErrorStarting, RetryAfter: 250 * time.Millisecond}, FailureShareNotReady},
		{"relay retryable", &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: 2 * time.Second}, FailureRelayUnavailable},
		{"relay stopped", &relayv2.RelayError{Code: v2.ErrorStopped}, FailureRelayStopped},
		{"relay denied", &relayv2.RelayError{Code: v2.ErrorAccessDenied}, FailureRelayAccessDenied},
		{"auth denied", &relayset.AuthorizationError{State: relayset.AuthorizationDenied}, FailureRelayAccessDenied},
		{"auth pending", &relayset.AuthorizationError{State: relayset.AuthorizationPendingSetup}, FailureRelayUnavailable},
		{"boundary fault busy", transferfault.Wrap(faultBusy, errors.New("busy")), FailureOutputBusy},
		{"boundary catalog", transferfault.Wrap(faultCat, errors.New("cat")), FailureCatalogUnavailable},
		{"boundary catalog stale", transferfault.Wrap(faultCatalogStale, errors.New("stale")), FailureSourceChanged},
		{"boundary session", transferfault.Wrap(faultSess, errors.New("sess")), FailureSessionFailed},
		{"boundary ck busy", transferfault.Wrap(faultCkBusy, errors.New("ck")), FailureOutputBusy},
		{"directory unavailable", &networkdirectory.UnavailableError{}, FailureNetworkUnavailable},
		{"proxy authentication", &NetworkUnavailableError{Reason: NetworkProxyAuth}, FailureProxyAuth},
		{"proxy certificate", &NetworkUnavailableError{Reason: NetworkProxyCertificate}, FailureProxyCertificate},
		{"proxy configuration", &NetworkUnavailableError{Reason: NetworkProxyConfig}, FailureProxyConfig},
		{"proxy unavailable", &NetworkUnavailableError{Reason: NetworkProxyUnavailable}, FailureProxyUnavailable},
		{"ws dial", &relayv2.WebSocketDialError{}, FailureRelayUnavailable},
		{"socket", &relayv2.SocketError{}, FailureRelayUnavailable},
		{"canceled", context.Canceled, FailureCanceled},
		{"deadline", relayset.ErrReceiverWaitExpired, FailureDeadline},
		{"network runtime", networkruntime.ErrUnavailable, FailureNetworkUnavailable},
		{"receiver unavailable", relayset.ErrReceiverUnavailable, FailureRelayNotFound},
		{"alias unresolved at join expiry", errors.Join(relayset.ErrReceiverUnavailable, networkruntime.ErrAliasUnresolved), FailureRelayAliasUnresolved},
		{"share stopped", relayset.ErrReceiverShareStopped, FailureShareStopped},
		{"receiver auth", relayset.ErrReceiverAuthentication, FailureSessionFailed},
		{"per-endpoint descriptor auth stays session failed", errors.Join(relayset.ErrReceiverAuthentication, liveshare.ErrDescriptorAuthentication), FailureSessionFailed},
		{"relay protocol", relayv2.ErrProtocol, FailureRelayUnavailable},
		{"relay closed", relayv2.ErrClosed, FailureRelayUnavailable},
		{"relay session retired", relayv2.ErrSessionRetired, FailureRelayUnavailable},
		{"webrtc closed", wsrtc.ErrChannelClosed, FailureDirectUnavailable},
		{"output busy", output.ErrBusy, FailureOutputBusy},
		{"path error", &fs.PathError{Op: "open", Path: "x", Err: errors.New("io")}, FailureOutputFailed},
		{"url error", &url.Error{Op: "get", URL: "x", Err: errors.New("net")}, FailureRelayUnavailable},
		{"net op error", &net.OpError{Op: "dial", Err: errors.New("net")}, FailureRelayUnavailable},
		{"unexpected", errors.New("unknown"), FailureUnexpected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := DescribeFailure(tc.err)
			if !ok || got.Code != tc.want {
				t.Fatalf("DescribeFailure() = (%+v, %v), want %q", got, ok, tc.want)
			}
			if !got.DiagnosticValue().Present() {
				t.Fatal("missing diagnostic value")
			}
		})
	}
}

func TestProxyDiagnosisRequiresAgreementAcrossRelayAttempts(t *testing.T) {
	dial := func(problem proxyroute.Problem) error {
		return &relayv2.WebSocketDialError{Cause: &url.Error{Op: "Get", URL: "https://relay.example", Err: &proxyroute.Failure{Problem: problem}}}
	}
	auth, config := dial(proxyroute.Authentication), dial(proxyroute.Configuration)
	certificate := dial(proxyroute.Certificate)
	blocked := &NetworkUnavailableError{Reason: NetworkProxyAuth}
	registration := &relayset.RegistrationFailure{URL: "https://relay.example", Cause: &relayv2.RegistrationNotSentError{Cause: auth}}
	direct := &relayv2.WebSocketDialError{StatusCode: 503}
	for _, tc := range []struct {
		err  error
		want FailureCode
	}{
		{receive.Failure{Cause: config}, FailureProxyConfig},
		{receive.Failure{Cause: blocked}, FailureProxyAuth},
		{errors.Join(blocked, direct), FailureNetworkUnavailable},
		{dial(proxyroute.Connection), FailureProxyUnavailable},
		{errors.Join(registration, auth), FailureProxyAuth},
		{errors.Join(certificate, certificate), FailureProxyCertificate},
		{errors.Join(certificate, auth), FailureRelayUnavailable},
		{errors.Join(certificate, direct), FailureRelayUnavailable},
		{errors.Join(auth, config), FailureRelayUnavailable},
		{errors.Join(registration, errors.Join(auth, direct)), FailureRelayUnavailable},
		{errors.Join(direct, registration), FailureRelayUnavailable},
		{&relayv2.WebSocketDialError{StatusCode: 407}, FailureRelayUnavailable},
		{errors.Join(auth, &relayv2.RelayError{Code: v2.ErrorAccessDenied}), FailureRelayAccessDenied},
	} {
		if got, ok := DescribeFailure(tc.err); !ok || got.Code != tc.want {
			t.Errorf("%v: got %v, want %v", tc.err, got.Code, tc.want)
		}
	}
}

func TestDescribeFailurePrecedenceAndFallthrough(t *testing.T) {
	hint, _ := networkendpoint.WebSocketBaseHint("wss://relay.example/ws")
	body, err := protocolsession.EncodeSessionTerminal(protocolsession.SessionTerminal{Code: session.SessionStoppedCode, Message: "Sender stopped"})
	if err != nil {
		t.Fatal(err)
	}
	message, err := protocolsession.NewMessage(protocolsession.MessageSessionTerminal, nil, body)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		err            error
		wantCode       FailureCode
		wantRetryAfter time.Duration
		wantHint       networkendpoint.RelayBaseHint
	}{
		{
			name:     "receive failure beats wrapped source error",
			err:      receive.Failure{Code: receive.FailureOutputNeedsAttention, Cause: &catalog.SourceError{Failure: catalog.SourceFailureMissing}},
			wantCode: FailureOutputNeedsAttention,
		},
		{
			name:     "unknown source failure falls through to sibling domain error",
			err:      errors.Join(&catalog.SourceError{Failure: 0}, &catalog.SelectionNameCollisionError{FirstLabel: "a", SecondLabel: "A"}),
			wantCode: FailureSelectionCollision,
		},
		{
			name:     "unknown relay error code falls through to dial error",
			err:      errors.Join(&relayv2.RelayError{Code: v2.ErrorCode(255)}, &relayv2.WebSocketDialError{}),
			wantCode: FailureRelayUnavailable,
		},
		{
			name:     "unknown authorization state falls through to socket error",
			err:      errors.Join(&relayset.AuthorizationError{State: relayset.AuthorizationState(255)}, &relayv2.SocketError{}),
			wantCode: FailureRelayUnavailable,
		},
		{
			name:     "authenticated sender stop supersedes route loss",
			err:      errors.Join(session.ErrRuntimeClosed, protocolsession.NewPeerSessionTerminalError(message)),
			wantCode: FailureShareStopped,
		},
		{
			name:     "close without authenticated stop preserves route failure",
			err:      errors.Join(session.ErrRuntimeClosed, protocolsession.ErrPeerSessionTerminal, &relayv2.RelayError{Code: v2.ErrorNotFound}),
			wantCode: FailureRelayNotFound,
		},
		{
			name:     "aggregate share stopped supersedes single relay stopped",
			err:      errors.Join(relayset.ErrReceiverShareStopped, &relayv2.RelayError{Code: v2.ErrorStopped}),
			wantCode: FailureShareStopped,
		},
		{
			name:     "explicit receiver wait expiry supersedes dial failure",
			err:      errors.Join(relayset.ErrReceiverWaitExpired, &relayv2.WebSocketDialError{}),
			wantCode: FailureDeadline,
		},
		{
			name:     "explicit receiver wait expiry supersedes relay not found",
			err:      errors.Join(relayset.ErrReceiverWaitExpired, &relayv2.RelayError{Code: v2.ErrorNotFound}),
			wantCode: FailureDeadline,
		},
		{
			name:     "initial join timeout preserves dial unavailability",
			err:      errors.Join(relayset.ErrReceiverUnavailable, &relayv2.WebSocketDialError{}),
			wantCode: FailureRelayUnavailable,
		},
		{
			name:           "initial join timeout preserves retry after",
			err:            errors.Join(relayset.ErrReceiverUnavailable, &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: 3 * time.Second}),
			wantCode:       FailureRelayUnavailable,
			wantRetryAfter: 3 * time.Second,
		},
		{
			name:     "initial join timeout preserves route hint",
			err:      errors.Join(relayset.ErrReceiverUnavailable, &relayv2.WebSocketRouteError{BaseHint: hint}),
			wantCode: FailureRelayRouteNotFound,
			wantHint: hint,
		},
		{
			name:     "initial join timeout maps relay not found",
			err:      errors.Join(relayset.ErrReceiverUnavailable, &relayv2.RelayError{Code: v2.ErrorNotFound}),
			wantCode: FailureRelayNotFound,
		},
		{
			name:           "initial join timeout maps share not ready with retry after",
			err:            errors.Join(relayset.ErrReceiverUnavailable, &relayv2.RelayError{Code: v2.ErrorStarting, RetryAfter: 250 * time.Millisecond}),
			wantCode:       FailureShareNotReady,
			wantRetryAfter: 250 * time.Millisecond,
		},
		{
			name:     "cancellation does not hide teardown transport failure",
			err:      errors.Join(context.Canceled, &relayv2.SocketError{}),
			wantCode: FailureRelayUnavailable,
		},
		{
			// A per-endpoint descriptor auth failure plus an unreachable extra
			// relay keeps the outage as the final verdict (relay_unavailable).
			name: "descriptor auth does not hide a concurrent relay outage",
			err: errors.Join(
				relayset.ErrReceiverUnavailable,
				errors.Join(
					errors.Join(relayset.ErrReceiverAuthentication, liveshare.ErrDescriptorAuthentication),
					&relayv2.WebSocketDialError{},
				),
			),
			wantCode: FailureRelayUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := DescribeFailure(tc.err)
			if !ok || got.Code != tc.wantCode {
				t.Fatalf("DescribeFailure() = (%+v, %v), want code %q", got, ok, tc.wantCode)
			}
			if got.RetryAfter != tc.wantRetryAfter {
				t.Fatalf("RetryAfter = %v, want %v", got.RetryAfter, tc.wantRetryAfter)
			}
			if got.RelayBaseHint != tc.wantHint {
				t.Fatalf("RelayBaseHint = %+v, want %+v", got.RelayBaseHint, tc.wantHint)
			}
		})
	}
}

func TestDescribeFailureProjectsSessionReplacementCauseWithSafetyGuards(t *testing.T) {
	sessionTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	sessionProtocol, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
	if err != nil {
		t.Fatal(err)
	}
	hint, ok := networkendpoint.WebSocketBaseHint("wss://relay.example" + networkendpoint.WebSocketPath)
	if !ok {
		t.Fatal("missing websocket base hint")
	}

	cases := []struct {
		name      string
		failure   receive.Failure
		wantCode  FailureCode
		wantFault transferfault.Fault
		wantHint  networkendpoint.RelayBaseHint
	}{
		{
			name: "wait timeout expiry classifies as deadline while keeping transport fault",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: errors.Join(relayset.ErrReceiverWaitExpired, &relayv2.RelayError{Code: v2.ErrorNotFound}),
			},
			wantCode:  FailureDeadline,
			wantFault: sessionTransport,
		},
		{
			name: "relay access denied survives session transport",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			},
			wantCode:  FailureRelayAccessDenied,
			wantFault: sessionTransport,
		},
		{
			name: "relay route error preserves base hint",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: &relayv2.WebSocketRouteError{BaseHint: hint},
			},
			wantCode:  FailureRelayRouteNotFound,
			wantFault: sessionTransport,
			wantHint:  hint,
		},
		{
			name: "replacement connectivity code maps directly",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: receive.Failure{Code: receive.FailurePeerNegotiation},
			},
			wantCode:  FailureDirectUnavailable,
			wantFault: sessionTransport,
		},
		{
			name: "replacement descriptor auth stays session failed rather than invalid capability",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: errors.Join(relayset.ErrReceiverAuthentication, liveshare.ErrDescriptorAuthentication),
			},
			wantCode:  FailureSessionFailed,
			wantFault: sessionTransport,
		},
		{
			name: "protocol boundary inside replacement preserves protocol fault",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: transferfault.Wrap(sessionProtocol, errors.New("bad handshake")),
			},
			wantCode:  FailureSessionFailed,
			wantFault: sessionProtocol,
		},
		{
			name: "bare context canceled cannot hijack session transport",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: context.Canceled,
			},
			wantCode:  FailureSessionFailed,
			wantFault: sessionTransport,
		},
		{
			name: "bare child deadline cannot hijack session transport",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: context.DeadlineExceeded,
			},
			wantCode:  FailureSessionFailed,
			wantFault: sessionTransport,
		},
		{
			name: "local fs error cannot hijack session transport",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: &fs.PathError{Op: "open", Path: "x", Err: errors.New("io")},
			},
			wantCode:  FailureSessionFailed,
			wantFault: sessionTransport,
		},
		{
			name: "opaque error falls back to session failed rather than unexpected",
			failure: receive.Failure{
				Fault:            sessionTransport,
				ReplacementCause: errors.New("opaque transport error"),
			},
			wantCode:  FailureSessionFailed,
			wantFault: sessionTransport,
		},
		{
			name: "non-transport session fault ignores replacement cause",
			failure: receive.Failure{
				Fault:            sessionProtocol,
				ReplacementCause: relayset.ErrReceiverWaitExpired,
			},
			wantCode:  FailureSessionFailed,
			wantFault: sessionProtocol,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := DescribeFailure(tc.failure)
			if !ok || got.Code != tc.wantCode || got.Fault != tc.wantFault || got.RelayBaseHint != tc.wantHint {
				t.Fatalf("DescribeFailure() = (%+v, %v), want code=%q fault=%v hint=%+v",
					got, ok, tc.wantCode, tc.wantFault, tc.wantHint)
			}
		})
	}
}

func TestWorkflowEventTranslationAndDiagnosticRecords(t *testing.T) {
	origin, err := NormalizeRelayOrigin("https://relay.example:8443/path?secret=1")
	if err != nil || origin.Scheme != "wss" || origin.Host != "relay.example" || origin.Port != 8443 || origin.HostPort() != "relay.example:8443" {
		t.Fatalf("origin = %+v, err=%v", origin, err)
	}
	endpoint, err := v2.NormalizeRelayEndpoint("https://relay.example:8443")
	if err != nil {
		t.Fatal(err)
	}

	var emitted []task.Event
	publish := func(obs task.Observation) bool {
		emitted = append(emitted, obs.Event)
		return true
	}
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	run := func(wf string, ev task.Event) {
		translateWorkflowEvent(wf, task.Observation{TaskID: "eng:1", At: now, Event: ev}, publish)
	}

	run("share", share.Observation{RelayAvailability: &relayset.SenderAvailability{Available: 1, Total: 2, EverReady: true}})
	run("share", share.Observation{RelayAttempt: &share.RelayAttempt{
		Endpoint: endpoint,
		Attempt:  relayset.Attempt{Number: 1, State: relayset.AttemptAuthorization, Authorization: serviceauthority.AdmissionPendingAttribution, ShareInstance: [16]byte{1}},
	}})
	run("share", share.Observation{RelayAttempt: &share.RelayAttempt{
		Endpoint: endpoint,
		Attempt:  relayset.Attempt{Number: 1, State: relayset.AttemptAuthorization, Authorization: serviceauthority.AdmissionAnonymousDisallowed, Terminal: true, AfterDial: true, Duration: 250 * time.Millisecond, Failure: &relayset.AuthorizationError{State: relayset.AuthorizationAnonymousDisallowed}, ShareInstance: [16]byte{1}},
	}})
	run("share", share.Observation{RelayAttempt: &share.RelayAttempt{
		Endpoint: endpoint,
		Attempt:  relayset.Attempt{Number: 1, State: relayset.AttemptAuthorization, Generation: 0, Authorization: serviceauthority.AdmissionDenied, Terminal: true, Failure: &relayset.AuthorizationError{State: relayset.AuthorizationDenied}, ShareInstance: [16]byte{1}},
	}})
	run("share", share.Observation{RelayAttempt: &share.RelayAttempt{
		Endpoint: endpoint,
		Attempt:  relayset.Attempt{Number: 2, State: relayset.AttemptAuthorization, Generation: 1, Authorization: serviceauthority.AdmissionExpired, ShareInstance: [16]byte{1}},
	}})
	run("share", share.Observation{RelayAttempt: &share.RelayAttempt{
		Endpoint: endpoint,
		Attempt:  relayset.Attempt{Number: 2, State: relayset.AttemptFailed, Failure: &relayv2.RelayError{Code: v2.ErrorAccessDenied}, Generation: 1, Terminal: true, ShareInstance: [16]byte{1}},
	}})
	run("share", share.Observation{RelayAttempt: &share.RelayAttempt{
		Endpoint: endpoint,
		Attempt:  relayset.Attempt{Number: 1, State: relayset.AttemptFailed, Failure: &relayv2.WebSocketRouteError{}, ShareInstance: [16]byte{1}},
	}})
	run("share", share.SourceOmissionsObserved{Summary: catalog.SourceOmissions{Count: 1, Samples: []catalog.SourceOmission{{Reason: catalog.SourceOmissionSymbolicLink}}}})
	run("receive", receive.RelayConnected{Endpoint: endpoint})
	run("receive", receive.RecoveryObserved{Value: relayset.ReceiverRecoveryObservation{
		Endpoint: "https://relay.example:8443", Attempt: 1, Phase: relayset.ReceiverRecoverySuperseded,
		ProtocolSessionID: [16]byte{2},
	}})
	run("receive", receive.RecoveryObserved{Value: relayset.ReceiverRecoveryObservation{
		Endpoint: "https://relay.example:8443", Attempt: 2, Phase: relayset.ReceiverRecoveryRetrying,
		Err: errors.New("down"), ProtocolSessionID: [16]byte{2},
	}})
	run("receive", receive.ContentPathObserved{Path: receive.ContentPathDirectAndRelay})
	run("receive", receive.FallbackObserved{Code: receive.FailurePeerNegotiation})
	run("receive", receive.LaneAdopted{Session: protocolsession.ProtocolSessionID{3}, Lane: session.LaneIdentity{ID: 1, Epoch: 2}})
	run("receive", receive.ProgressObserved{
		Operation: receivecontract.OperationID{4}, Job: transfer.TransferJobID{5},
		Value: transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
	})

	if len(emitted) != 15 {
		t.Fatalf("emitted=%d, want 15", len(emitted))
	}
	superseded, ok := emitted[9].(RelayRecovery)
	if !ok || superseded.State != RelayRecoverySuperseded || superseded.Attempt != 1 || superseded.Failure != nil || superseded.Terminal || superseded.ProtocolSessionID != ([16]byte{2}) {
		t.Fatalf("emitted[9] = %#v, want non-failure RelayRecoverySuperseded correlated to session", emitted[9])
	}
	if rec := superseded.DiagnosticRecord(); rec.Name() != "relay_recovering" ||
		rec.Payload().Get("state").Text() != "superseded" ||
		rec.Payload().Get("failure").Present() ||
		!rec.Correlation().Get("protocol_session_id").Present() {
		t.Fatalf("superseded diagnostic = %+v, want state=superseded without failure and with protocol_session_id", rec)
	}
	authWaiting, ok := emitted[1].(RelayAuthorization)
	if !ok || authWaiting.State != serviceauthority.AdmissionPendingAttribution || authWaiting.Terminal || authWaiting.Failure != nil {
		t.Fatalf("emitted[1] = %#v, want non-terminal RelayAuthorization", emitted[1])
	}
	if rec := authWaiting.DiagnosticRecord(); rec.Name() != "relay_authorization" || rec.Payload().Get("state").Text() != "pending_attribution" {
		t.Fatalf("authWaiting diagnostic = %+v", rec)
	}
	authExcluded, ok := emitted[2].(RelayAuthorization)
	if !ok || authExcluded.State != serviceauthority.AdmissionAnonymousDisallowed || !authExcluded.Terminal || !authExcluded.AfterDial || authExcluded.Duration != 250*time.Millisecond || authExcluded.Failure != nil {
		t.Fatalf("emitted[2] = %#v, want terminal post-dial RelayAuthorization anonymous_disallowed with duration 250ms and no Failure", emitted[2])
	}
	if rec := authExcluded.DiagnosticRecord(); rec.Payload().Get("failure").Present() ||
		!rec.Payload().Get("after_dial").Bool() || rec.Payload().Get("duration_ms").Uint() != 250 {
		t.Fatalf("authExcluded diagnostic = %+v, want after_dial=true duration_ms=250 without failure", rec)
	}
	authDenied, ok := emitted[3].(RelayAuthorization)
	if !ok || authDenied.State != serviceauthority.AdmissionDenied || authDenied.Generation != 0 || !authDenied.Terminal || authDenied.Failure == nil || authDenied.Failure.Code != FailureRelayAccessDenied {
		t.Fatalf("emitted[3] = %#v, want terminal RelayAuthorization denied with FailureRelayAccessDenied", emitted[3])
	}
	recoveryAuth, ok := emitted[4].(RelayAuthorization)
	if !ok || recoveryAuth.State != serviceauthority.AdmissionExpired || recoveryAuth.Generation != 1 || recoveryAuth.Terminal || recoveryAuth.Failure != nil {
		t.Fatalf("emitted[4] = %#v, want recovery RelayAuthorization expired at generation 1", emitted[4])
	}
	if rec := recoveryAuth.DiagnosticRecord(); rec.Payload().Get("connection_generation").Uint() != 1 {
		t.Fatalf("recoveryAuth diagnostic missing connection_generation=1: %+v", rec)
	}
	postPubDenied, ok := emitted[5].(RelayRecovery)
	if !ok || postPubDenied.State != RelayRecoveryFailed || postPubDenied.Generation != 1 || !postPubDenied.Terminal || postPubDenied.Failure == nil || postPubDenied.Failure.Code != FailureRelayAccessDenied {
		t.Fatalf("emitted[5] = %#v, want post-publication RelayRecovery failure with FailureRelayAccessDenied", emitted[5])
	}
	for _, ev := range emitted {
		source, ok := ev.(diagnostics.Source)
		if !ok || !source.DiagnosticRecord().Valid() {
			t.Fatalf("event %T produced invalid diagnostic record", ev)
		}
	}
}

func TestInvalidNameAndFilesystemRootSelectionFailuresPreserveContext(t *testing.T) {
	f, ok := DescribeFailure(&catalog.SelectionError{
		Label: "notes\u200b.txt",
		Cause: &catalog.InvalidNameError{Reason: catalog.InvalidNameControlOrFormat, Character: '\u200b', HasCharacter: true},
	})
	if !ok || !f.Valid() || f.Code != FailureSourceInvalidName || f.SourcePath != "notes\u200b.txt" ||
		f.SourceInvalidName.Reason != InvalidNameControlOrFormat || f.SourceInvalidName.CodePoint() != "U+200B" {
		t.Fatalf("invalid name selection failure = (%+v, %v)", f, ok)
	}
	diag := f.DiagnosticValue()
	if diag.Get("invalid_name_reason").Text() != "control_or_format" ||
		diag.Get("invalid_name_code_point").Text() != "U+200B" {
		t.Fatalf("invalid name diagnostic = %+v", diag)
	}

	withoutChar, ok := DescribeFailure(&catalog.SelectionError{
		Label: "notes.txt",
		Cause: &catalog.InvalidNameError{Reason: catalog.InvalidNameControlOrFormat},
	})
	if !ok || !withoutChar.Valid() || withoutChar.SourceInvalidName.HasCharacter || withoutChar.SourceInvalidName.CodePoint() != "" {
		t.Fatalf("control/format error without character fabricated code point: (%+v, %v)", withoutChar, ok)
	}
	nulChar, ok := DescribeFailure(&catalog.SelectionError{
		Label: "notes\x00.txt",
		Cause: &catalog.InvalidNameError{Reason: catalog.InvalidNameControlOrFormat, Character: '\x00', HasCharacter: true},
	})
	if !ok || !nulChar.Valid() || nulChar.SourceInvalidName.CodePoint() != "U+0000" {
		t.Fatalf("explicit NUL character did not preserve U+0000: (%+v, %v)", nulChar, ok)
	}
	unrejectedChar, ok := DescribeFailure(&catalog.SelectionError{
		Label: "notes.txt",
		Cause: &catalog.InvalidNameError{Reason: catalog.InvalidNameControlOrFormat, Character: 'a', HasCharacter: true},
	})
	if !ok || !unrejectedChar.Valid() || unrejectedChar.SourceInvalidName.Reason != InvalidNameControlOrFormat ||
		unrejectedChar.SourceInvalidName.HasCharacter || unrejectedChar.SourceInvalidName.CodePoint() != "" {
		t.Fatalf("unrejected character dropped valid reason or leaked code point: (%+v, %v)", unrejectedChar, ok)
	}
	if got := (SourceInvalidName{Reason: InvalidNameTooLong, Character: '\u200b', HasCharacter: true}).CodePoint(); got != "" {
		t.Fatalf("non-control reason emitted code point %q", got)
	}

	rootFailure, ok := DescribeFailure(&catalog.SelectionError{
		Label: `D:\`,
		Cause: catalog.ErrFilesystemRootSelection,
	})
	if !ok || !rootFailure.Valid() || rootFailure.Code != FailureSourceFilesystemRoot || rootFailure.SourcePath != `D:\` {
		t.Fatalf("filesystem root selection failure = (%+v, %v)", rootFailure, ok)
	}

	// CanonicalPath wraps ErrInvalidName inside ErrInvalidPath and must not
	// masquerade as a selected source name failure.
	_, pathErr := catalog.CanonicalPath("dir/bad\u200b.txt")
	if got, _ := DescribeFailure(pathErr); got.Code == FailureSourceInvalidName {
		t.Fatalf("CanonicalPath error misclassified as FailureSourceInvalidName: %+v", got)
	}
}

func TestCloudPlaceholderFailurePreservesPathAndOmissionRecordRedactsNames(t *testing.T) {
	f, ok := DescribeFailure(&catalog.SelectionError{
		Label: `C:\OneDrive\cloud.docx`,
		Cause: &catalog.SourceError{Failure: catalog.SourceFailureCloudPlaceholder},
	})
	if !ok || f.Code != FailureSourceCloudPlaceholder || f.SourcePath != `C:\OneDrive\cloud.docx` {
		t.Fatalf("cloud placeholder selection failure = (%+v, %v)", f, ok)
	}

	event := SourceOmissions{Summary: catalog.SourceOmissions{
		DirectoryPath: `C:\Users\alice\OneDrive\Private`,
		Count:         23,
		ReasonCounts: catalog.SourceOmissionCounts{
			catalog.SourceOmissionCloudPlaceholder: 3,
			catalog.SourceOmissionNameCollision:    20,
		},
		Samples: []catalog.SourceOmission{
			{Name: "secret-cloud.docx", Reason: catalog.SourceOmissionCloudPlaceholder},
			catalog.NewSiblingCollisionOmission("Report.txt", "report.txt"),
		},
	}}
	record := event.DiagnosticRecord()
	if !record.Valid() || record.Name() != "source_omissions" {
		t.Fatalf("unexpected record: %+v", record)
	}
	payload := record.Payload()
	counts := payload.Get("reason_counts").Elements()
	if payload.Get("count").Uint() != 23 || len(counts) != 2 ||
		counts[0].Get("reason").Text() != string(catalog.SourceOmissionCloudPlaceholder) || counts[0].Get("count").Uint() != 3 ||
		counts[1].Get("reason").Text() != string(catalog.SourceOmissionNameCollision) || counts[1].Get("count").Uint() != 20 {
		t.Fatalf("support log lost unsampled omissions: %v", payload)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	body := string(encoded)
	for _, secret := range []string{"secret-cloud.docx", "Report.txt", "report.txt", "Private", "collides"} {
		if strings.Contains(body, secret) {
			t.Fatalf("default diagnostic record leaked %q: %s", secret, body)
		}
	}
}

func TestRelayOriginHostPortFormatsIPv6WithBrackets(t *testing.T) {
	cases := []struct {
		raw          string
		wantScheme   string
		wantHost     string
		wantPort     uint16
		wantHostPort string
	}{
		{"https://relay.example:8443/path?secret=1", "wss", "relay.example", 8443, "relay.example:8443"},
		{"http://127.0.0.1:8080/ws", "ws", "127.0.0.1", 8080, "127.0.0.1:8080"},
		{"https://[::1]:8443/path?secret=1", "wss", "::1", 8443, "[::1]:8443"},
		{"ws://[2001:db8::1]", "ws", "2001:db8::1", 80, "[2001:db8::1]:80"},
	}
	for _, tc := range cases {
		origin, err := NormalizeRelayOrigin(tc.raw)
		if err != nil {
			t.Fatalf("NormalizeRelayOrigin(%q) error = %v", tc.raw, err)
		}
		if origin.Scheme != tc.wantScheme || origin.Host != tc.wantHost || origin.Port != tc.wantPort {
			t.Fatalf("NormalizeRelayOrigin(%q) = %+v, want scheme=%q host=%q port=%d", tc.raw, origin, tc.wantScheme, tc.wantHost, tc.wantPort)
		}
		if got := origin.HostPort(); got != tc.wantHostPort {
			t.Fatalf("NormalizeRelayOrigin(%q).HostPort() = %q, want %q", tc.raw, got, tc.wantHostPort)
		}
		host, port, err := net.SplitHostPort(origin.HostPort())
		if err != nil || host != tc.wantHost || port != strconv.FormatUint(uint64(tc.wantPort), 10) {
			t.Fatalf("SplitHostPort(%q) = (%q, %q, %v), want (%q, %d, nil)", origin.HostPort(), host, port, err, tc.wantHost, tc.wantPort)
		}
		if gotHost := origin.diagnosticValue().Get("host").Text(); gotHost != tc.wantHost {
			t.Fatalf("diagnosticValue().host = %q, want %q", gotHost, tc.wantHost)
		}
	}
}

func TestDescribeFailureReportsMidTransferNoSpaceAsOutputNoSpace(t *testing.T) {
	noSpace, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
	if err != nil {
		t.Fatal(err)
	}
	stateIO, err := transferfault.NewOutput(transferfault.ScopeFileLocal, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}

	got, ok := DescribeFailure(receive.Failure{Fault: noSpace})
	if !ok || got.Code != FailureOutputNoSpace || got.DestinationBinding != 0 ||
		got.Fault != noSpace || !got.Valid() {
		t.Fatalf("DescribeFailure(no-space fault) = (%+v, %t), want valid %q without destination binding", got, ok, FailureOutputNoSpace)
	}
	if diagCode := got.DiagnosticValue().Get("code").Text(); diagCode != string(FailureOutputNoSpace) {
		t.Fatalf("DiagnosticValue code = %q, want %q", diagCode, FailureOutputNoSpace)
	}
	// Other state I/O faults must keep their opaque classification.
	generic, ok := DescribeFailure(receive.Failure{Fault: stateIO})
	if !ok || generic.Code != FailureOutputFailed || generic.DestinationBinding != 0 {
		t.Fatalf("DescribeFailure(state I/O fault) = (%+v, %t), want %q", generic, ok, FailureOutputFailed)
	}
}

func TestDescribeFailureProjectsDestinationBindingAndRedactsPath(t *testing.T) {
	ownershipFault, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputOwnership)
	if err != nil {
		t.Fatal(err)
	}
	unsupportedFault, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputUnsupportedFilesystem)
	if err != nil {
		t.Fatal(err)
	}
	noSpaceFault, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
	if err != nil {
		t.Fatal(err)
	}
	const secretDir = `/private/user/downloads`

	for _, tc := range []struct {
		name       string
		diagnostic output.FailureDiagnostic
		wantReason DestinationBindingReason
	}{
		{"access denied", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingAccessDenied, Fault: ownershipFault}, DestinationBindingAccessDenied},
		{"not found", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingNotFound, Fault: ownershipFault}, DestinationBindingNotFound},
		{"not a directory", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingNotADirectory, Fault: ownershipFault}, DestinationBindingNotADirectory},
		{"read only", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingReadOnly, Fault: ownershipFault}, DestinationBindingReadOnly},
		{"unsupported", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingUnsupportedFilesystem, Fault: unsupportedFault}, DestinationBindingUnsupportedFilesystem},
		{"unsupported inferred from fault", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, Fault: unsupportedFault}, DestinationBindingUnsupportedFilesystem},
		{"no space", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingNoSpace, Fault: noSpaceFault}, DestinationBindingNoSpace},
		{"no space inferred from fault", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, Fault: noSpaceFault}, DestinationBindingNoSpace},
		{"in use", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingInUse, Fault: ownershipFault}, DestinationBindingInUse},
		{"io", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingIO, Fault: ownershipFault}, DestinationBindingIO},
		{"changed", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingChanged, Fault: ownershipFault}, DestinationBindingChanged},
		{"invalid path", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: DestinationBindingInvalidPath, Fault: ownershipFault}, DestinationBindingInvalidPath},
		{"unclassified", output.FailureDiagnostic{Stage: output.FailureDestinationBinding, Fault: ownershipFault}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sealed, ok := output.SealFailure(errors.New("bind failed"), tc.diagnostic)
			if !ok {
				t.Fatalf("SealFailure(%+v) failed", tc.diagnostic)
			}
			got, ok := DescribeFailure(receive.Failure{Destination: secretDir, Cause: sealed})
			if !ok || got.Code != FailureDestinationBinding ||
				got.DestinationBinding != tc.wantReason ||
				got.DestinationPath != secretDir ||
				got.Fault != tc.diagnostic.Fault {
				t.Fatalf("DescribeFailure() = (%+v, %t), want code=%q reason=%v path=%q fault=%v",
					got, ok, FailureDestinationBinding, tc.wantReason, secretDir, tc.diagnostic.Fault)
			}
			encoded, err := json.Marshal(got.DiagnosticValue())
			if err != nil {
				t.Fatal(err)
			}
			body := string(encoded)
			if strings.Contains(body, "private") || strings.Contains(body, "downloads") {
				t.Fatalf("DiagnosticValue leaked destination path: %s", body)
			}
			if !strings.Contains(body, `"destination_binding_failed"`) {
				t.Fatalf("DiagnosticValue missing failure code: %s", body)
			}
			wantField := `"destination_binding_reason"`
			if tc.wantReason.Valid() {
				if !strings.Contains(body, wantField+`:"`+tc.wantReason.String()+`"`) {
					t.Fatalf("DiagnosticValue missing reason %q: %s", tc.wantReason.String(), body)
				}
			} else if strings.Contains(body, wantField) {
				t.Fatalf("unclassified DiagnosticValue emitted %s: %s", wantField, body)
			}
		})
	}

	canceled, ok := DescribeFailure(receive.Failure{Destination: secretDir, Cause: context.Canceled})
	if !ok || canceled.Code != FailureCanceled || canceled.DestinationPath != "" {
		t.Fatalf("canceled receive failure = (%+v, %t), want FailureCanceled without path", canceled, ok)
	}
	for _, tc := range []struct {
		name  string
		cause error
		diag  output.FailureDiagnostic
	}{
		{
			name:  "busy without fault",
			cause: errors.Join(output.ErrBusy, errors.New("busy")),
			diag:  output.FailureDiagnostic{Stage: output.FailureDestinationBinding},
		},
		{
			name:  "busy with ownership boundary fault",
			cause: errors.Join(output.ErrBusy, transferfault.Wrap(ownershipFault, errors.New("busy"))),
			diag:  output.FailureDiagnostic{Stage: output.FailureDestinationBinding, Fault: ownershipFault},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sealedBusy, ok := output.SealFailure(tc.cause, tc.diag)
			if !ok {
				t.Fatalf("SealFailure(%+v) failed", tc.diag)
			}
			busy, ok := DescribeFailure(sealedBusy)
			if !ok || busy.Code != FailureOutputBusy {
				t.Fatalf("busy binding failure = (%+v, %t), want FailureOutputBusy", busy, ok)
			}
		})
	}
	sealedContract, ok := output.SealFailure(transfer.ErrInvalidOutputBinding, output.FailureDiagnostic{Stage: output.FailureDestinationBinding})
	if !ok {
		t.Fatal("SealFailure(contract) failed")
	}
	if contract, ok := DescribeFailure(sealedContract); !ok || contract.Code != FailureOutputFailed {
		t.Fatalf("contract binding failure = (%+v, %t), want FailureOutputFailed", contract, ok)
	}
	mismatched := Failure{Code: FailureOutputFailed, DestinationBinding: DestinationBindingReadOnly}
	if mismatched.Valid() {
		t.Fatalf("mismatched destination binding accepted as valid: %+v", mismatched)
	}
	if encoded, err := json.Marshal(mismatched.DiagnosticValue()); err != nil || strings.Contains(string(encoded), "destination_binding_reason") {
		t.Fatalf("mismatched DiagnosticValue = (%s, %v), want no destination_binding_reason", encoded, err)
	}
	if (Failure{Code: FailureDestinationBinding, DestinationBinding: DestinationBindingReason(255)}).Valid() {
		t.Fatal("unknown destination binding reason accepted as valid")
	}
}

func TestTranslateReceiveWarningSessionUnsafeAndTruncation(t *testing.T) {
	sessionFault, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
	if err != nil {
		t.Fatal(err)
	}
	boundaryErr := transferfault.Wrap(sessionFault, protocolsession.ErrInvalidOperationFailure)

	for _, tc := range []struct {
		name      string
		code      receive.FailureCode
		cause     error
		wantCode  FailureCode
		wantFault transferfault.Fault
	}{
		{
			name:     "peer protocol with raw error maps to session failed",
			code:     receive.FailurePeerSessionProtocol,
			cause:    protocolsession.ErrAuthenticatedOperationViolation,
			wantCode: FailureSessionFailed,
		},
		{
			name:     "peer protocol without cause maps to session failed",
			code:     receive.FailurePeerSessionProtocol,
			wantCode: FailureSessionFailed,
		},
		{
			name:     "truncated diagnostics fail conservative to unexpected even with boundary error",
			code:     receive.FailureUnexpected,
			cause:    boundaryErr,
			wantCode: FailureUnexpected,
		},
		{
			name:     "peer negotiation still maps to direct unavailable",
			code:     receive.FailurePeerNegotiation,
			cause:    errors.New("ice failed"),
			wantCode: FailureDirectUnavailable,
		},
		{
			name:      "unclassified warning falls through to DescribeFailure",
			cause:     boundaryErr,
			wantCode:  FailureSessionFailed,
			wantFault: sessionFault,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := translateReceiveWarning(tc.code, tc.cause)
			if got.Code != tc.wantCode {
				t.Fatalf("translateReceiveWarning(%v, %v).Code = %q, want %q", tc.code, tc.cause, got.Code, tc.wantCode)
			}
			if tc.wantFault.Valid() && got.Fault != tc.wantFault {
				t.Fatalf("translateReceiveWarning(%v, %v).Fault = %+v, want %+v", tc.code, tc.cause, got.Fault, tc.wantFault)
			}
		})
	}
}

func TestTranslateReceiverRecoveryRequiresRecoveredForConnected(t *testing.T) {
	t.Parallel()
	const endpoint = "https://relay.example:8443"
	sessionID := [16]byte{9}
	for _, tc := range []struct {
		name         string
		obs          relayset.ReceiverRecoveryObservation
		wantRelevant bool
		wantGen      uint64
	}{
		{
			name: "initial attempt connect is suppressed",
			obs: relayset.ReceiverRecoveryObservation{
				Endpoint: endpoint, Attempt: 1, Phase: relayset.ReceiverRecoveryConnected,
				ConnectionGeneration: 1, Recovered: false, ProtocolSessionID: sessionID,
			},
			wantRelevant: false,
		},
		{
			name: "clean on-demand connect after supersession is suppressed",
			obs: relayset.ReceiverRecoveryObservation{
				Endpoint: endpoint, Attempt: 2, Phase: relayset.ReceiverRecoveryConnected,
				ConnectionGeneration: 1, Recovered: false, ProtocolSessionID: sessionID,
			},
			wantRelevant: false,
		},
		{
			name: "first connect after transient failure emits succeeded",
			obs: relayset.ReceiverRecoveryObservation{
				Endpoint: endpoint, Attempt: 3, Phase: relayset.ReceiverRecoveryConnected,
				ConnectionGeneration: 1, Recovered: true, ProtocolSessionID: sessionID,
			},
			wantRelevant: true,
			wantGen:      1,
		},
		{
			name: "reconnect on later generation emits succeeded",
			obs: relayset.ReceiverRecoveryObservation{
				Endpoint: endpoint, Attempt: 2, Phase: relayset.ReceiverRecoveryConnected,
				ConnectionGeneration: 2, Recovered: true, ProtocolSessionID: sessionID,
			},
			wantRelevant: true,
			wantGen:      2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, relevant := translateReceiverRecovery(tc.obs)
			if relevant != tc.wantRelevant {
				t.Fatalf("translateReceiverRecovery(%+v) relevant=%v, want %v (got=%+v)", tc.obs, relevant, tc.wantRelevant, got)
			}
			if !tc.wantRelevant {
				return
			}
			if got.State != RelayRecoverySucceeded || got.Generation != tc.wantGen || got.Attempt != tc.obs.Attempt || got.ProtocolSessionID != sessionID {
				t.Fatalf("translateReceiverRecovery(%+v) = %+v, want succeeded generation=%d attempt=%d", tc.obs, got, tc.wantGen, tc.obs.Attempt)
			}
		})
	}
}

func TestBrowseErrorRetryableAndRetryAfterClassification(t *testing.T) {
	t.Parallel()
	var shareID catalog.ShareInstance
	var dirID catalog.DirectoryID
	var attemptID catalog.ScanAttemptID
	shareID[0], dirID[0], attemptID[0] = 1, 2, 3

	staleFault, _ := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogDirectoryStale)
	unavailFault, _ := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogUnavailable)
	sessionFault, _ := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)

	staleWire, _ := catalogflow.NewDirectoryFailure(catalogflow.DirectoryFailure{
		ShareInstance: shareID, DirectoryID: dirID, AttemptID: attemptID,
		Code: catalogflow.DirectoryCodeStale, Retryable: false,
	})
	permWire, _ := catalogflow.NewDirectoryFailure(catalogflow.DirectoryFailure{
		ShareInstance: shareID, DirectoryID: dirID, AttemptID: attemptID,
		Code: catalogflow.DirectoryCodePermission, Retryable: false,
	})
	transientWire, _ := catalogflow.NewDirectoryFailure(catalogflow.DirectoryFailure{
		ShareInstance: shareID, DirectoryID: dirID, AttemptID: attemptID,
		Code: catalogflow.DirectoryCodeTransientIO, Retryable: true, RetryAfter: 2 * time.Second,
	})

	for _, tc := range []struct {
		name           string
		err            error
		wantRetryable  bool
		wantCode       FailureCode
		wantRetryAfter time.Duration
	}{
		{
			name:          "stale directory wire failure is non-retryable source_changed",
			err:           transferfault.Wrap(staleFault, staleWire),
			wantRetryable: false,
			wantCode:      FailureSourceChanged,
		},
		{
			name:          "permission directory wire failure is non-retryable catalog_unavailable",
			err:           transferfault.Wrap(unavailFault, permWire),
			wantRetryable: false,
			wantCode:      FailureCatalogUnavailable,
		},
		{
			name:           "transient directory wire failure is retryable and preserves retry-after",
			err:            transferfault.Wrap(unavailFault, transientWire),
			wantRetryable:  true,
			wantCode:       FailureCatalogUnavailable,
			wantRetryAfter: 2 * time.Second,
		},
		{
			name:          "raw ErrDirectoryStale is non-retryable source_changed",
			err:           catalog.ErrDirectoryStale,
			wantRetryable: false,
			wantCode:      FailureSourceChanged,
		},
		{
			name:          "session transport fault remains retryable",
			err:           transferfault.Wrap(sessionFault, errors.New("connection lost")),
			wantRetryable: true,
			wantCode:      FailureSessionFailed,
		},
		{
			name:          "share stopped is not retryable",
			err:           relayset.ErrReceiverShareStopped,
			wantRetryable: false,
			wantCode:      FailureShareStopped,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := BrowseErrorRetryable(tc.err); got != tc.wantRetryable {
				t.Fatalf("BrowseErrorRetryable(%v) = %v, want %v", tc.err, got, tc.wantRetryable)
			}
			described, ok := DescribeFailure(tc.err)
			if !ok || described.Code != tc.wantCode || described.RetryAfter != tc.wantRetryAfter {
				t.Fatalf("DescribeFailure(%v) = (%+v, %v), want code=%q retryAfter=%v", tc.err, described, ok, tc.wantCode, tc.wantRetryAfter)
			}
		})
	}
}
