package receive

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

// A virtual window ends at the first scheduled retry. A refusal never waits.
type recoveryWindow struct{ now time.Time }

func (w *recoveryWindow) Now() time.Time { return w.now }
func (w *recoveryWindow) Wait(context.Context, time.Duration, <-chan struct{}) error {
	w.now = w.now.Add(time.Minute)
	return nil
}

type CheckpointFixture struct {
	Share      string
	Candidates []string
}

type AttemptFixture struct {
	Share    string
	Outcomes map[string]string
}

func recoveryRelay(name string) string { return "https://" + name + ".example" }

func recoveryShare(t *testing.T, share string) link.Link {
	t.Helper()
	if share == "" {
		t.Fatal("missing share in recovery fixture")
	}
	capability := validSessionCapability(t)
	// Keep the public ID identical so a different read secret alone must protect the checkpoint.
	secret := sha256.Sum256([]byte(share))
	capability.ReadSecret = secret[:link.ReadSecretBytes]
	capability.Relays = nil
	return capability
}

func (f *CheckpointFixture) scope(t *testing.T) receivecontract.RecoveryScope {
	t.Helper()
	if f == nil {
		return receivecontract.RecoveryScope{}
	}
	saved := recoveryShare(t, f.Share)
	for _, name := range f.Candidates {
		saved.Relays = append(saved.Relays, recoveryRelay(name))
	}
	scope := receivecontract.NewRecoveryScope(saved)
	if scope.IsZero() {
		t.Fatal("invalid checkpoint fixture")
	}
	return scope
}

// The external test checks the engine's public failure code without making the
// receive package depend on its caller or exposing test seams in production.
func SettleRecoveryReports(t *testing.T, original *CheckpointFixture, current AttemptFixture) (task.Completion[Result], int) {
	t.Helper()
	capability, cause := current.attempt(t)
	prepared, authority := recoveryTestPreparation(t)
	prepared.scope = receivecontract.NewRecoveryScope(capability)
	if prepared.scope.IsZero() {
		t.Fatal("invalid current link fixture")
	}
	prepared.operation.RecoveryScope = original.scope(t)
	request := Request{Capability: capability, Connectivity: ConnectivityRelayOnly}
	completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
		*retained = prepared
		return preparationAttemptOutcome(preparationOutcome{step: stepNetworkFailure, failure: Failure{Cause: cause}})
	})
	return completed, authority.discards
}

func (f AttemptFixture) attempt(t *testing.T) (link.Link, error) {
	t.Helper()
	capability := recoveryShare(t, f.Share)
	var config relayset.ReceiverConfig
	var senderStop error
	failures := make(map[string]error)
	codes := map[string]v2.ErrorCode{"stopped": v2.ErrorStopped, "notFound": v2.ErrorNotFound,
		"accessDenied": v2.ErrorAccessDenied, "malformed": v2.ErrorMalformed}
	for _, name := range slices.Sorted(maps.Keys(f.Outcomes)) {
		base, report := recoveryRelay(name), f.Outcomes[name]
		switch report {
		case "senderStopped":
			senderStop = peerSessionTerminalError(t, session.SessionStoppedCode)
		case "unresolved":
			capability.NodeAliases = append(capability.NodeAliases, name)
			config.Discovery = func() ([]string, *relayset.PendingDiscovery) {
				return nil, &relayset.PendingDiscovery{
					Refresh: func(context.Context) error { return errors.New("offline") },
				}
			}
			continue
		case "timeout":
			failures[base] = context.DeadlineExceeded
		default:
			code, ok := codes[report]
			if !ok {
				t.Fatal(report)
			}
			failures[base] = &relayv2.RelayError{Code: code}
		}
		capability.Relays = append(capability.Relays, base)
	}
	if senderStop != nil {
		return capability, senderStop
	}
	config.Receiver = liveshare.ReceiverConfig{Capability: capability}
	config.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
		return nil, failures[dial.RelayBaseURL]
	}
	return capability, recoveryFailure(t, config)
}

func recoveryFailure(t *testing.T, config relayset.ReceiverConfig) error {
	t.Helper()
	evidence, err := diagnostics.NewStream(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := relayset.NewReceiverRecovery(relayset.ReceiverRecoveryOptions{
		Clock: &recoveryWindow{now: time.Unix(1, 0)}, Diagnostics: evidence.Sink(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = owner.Join(t.Context(), config)
	if err == nil {
		t.Fatal("unexpected join")
	}
	evidence.Close()
	for record := range evidence.Records() {
		if record.Name() != "receive.relay_selection" {
			continue
		}
		selection := record.Payload()
		if selection.Get("complete").Bool() != (config.Discovery == nil) ||
			selection.Get("confirmed_stop").Bool() != errors.Is(err, relayset.ErrReceiverShareStopped) {
			t.Fatalf("selection evidence disagrees with join: %v, err=%v", selection, err)
		}
		return err
	}
	t.Fatal("missing selection evidence")
	return nil
}
