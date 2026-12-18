package receive

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session"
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

func TestReceiverRecoveryContract(t *testing.T) {
	data, err := os.ReadFile("../../../core/testvectors/receiver-recovery.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Reports  []string
		Decision string
		Progress string
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(strings.Join(c.Reports, "+"), func(t *testing.T) {
			cause := recoveryFailure(t, c.Reports)
			prepared, authority := recoveryTestPreparation(t)
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				*retained = prepared
				return preparationAttemptOutcome(preparationOutcome{step: stepNetworkFailure, failure: Failure{Cause: cause}})
			})
			outcome := completed.Value.Recovery
			decision := "refused"
			if outcome.ShareStopped() {
				decision = "ended"
			} else if errors.Is(cause, relayset.ErrReceiverUnavailable) {
				decision = "retry"
			}
			wantDiscard := c.Progress == "discard"
			if decision != c.Decision || (authority.discards == 1) != wantDiscard ||
				(outcome.Retention == RetentionCheckpoints) == wantDiscard {
				t.Fatalf("decision=%s recovery=%+v discards=%d cause=%v", decision, outcome, authority.discards, cause)
			}
		})
	}
}

func recoveryFailure(t *testing.T, reports []string) error {
	t.Helper()
	config := relayset.ReceiverConfig{Receiver: liveshare.ReceiverConfig{Capability: link.Link{
		ShareID: base64.RawURLEncoding.EncodeToString(make([]byte, v2.ShareIDBytes)),
	}}}
	failures := make(map[string]error)
	codes := map[string]v2.ErrorCode{"stopped": v2.ErrorStopped, "notFound": v2.ErrorNotFound,
		"accessDenied": v2.ErrorAccessDenied, "malformed": v2.ErrorMalformed}
	for i, report := range reports {
		base := "https://" + string(rune('a'+i)) + ".example"
		switch report {
		case "senderStopped":
			return peerSessionTerminalError(t, session.SessionStoppedCode)
		case "unresolved":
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
		config.Receiver.Capability.Relays = append(config.Receiver.Capability.Relays, base)
	}
	config.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
		return nil, failures[dial.RelayBaseURL]
	}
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
