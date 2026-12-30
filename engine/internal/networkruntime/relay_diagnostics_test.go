package networkruntime

import (
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/networkconfig"
)

func TestRelayDiagnosticsKeepMountAndOmitRoutingQuery(t *testing.T) {
	const (
		mount = "https://relay.example/team%2fone%3Ftwo"
		route = mount + "?private-name=private-value&next=a?b"
	)
	selection := Selection{
		Decision: networkconfig.Decision{
			Candidates: []networkconfig.Candidate{{URL: route, Configured: true}, {URL: mount}},
			Filters:    []networkconfig.Filter{{Endpoint: route}},
		},
		Plan: relayplan.Plan{Standby: []relayplan.Candidate{{URL: route}}},
	}
	plan := selection.DiagnosticRecord().Payload()
	initial := plan.Get("initial_candidates").Elements()
	admission := AdmissionRecord(relayset.Admission{Endpoint: route, Primary: route}).Payload()
	fallback := FallbackRecord(relayset.Fallback{Active: []string{route}, Next: []string{route}}).Payload()
	attempt := diagnostics.Object(attemptFields(route, relayset.Attempt{State: relayset.AttemptSucceeded}, time.Time{}))
	for name, fields := range map[string]diagnostics.Value{
		"configured": initial[0],
		"filter":     plan.Get("filters").Elements()[0],
		"standby":    plan.Get("standby_relays").Elements()[0],
		"admission":  admission,
		"attempt":    attempt,
	} {
		if fields.Get("endpoint").Text() != mount || !fields.Get("has_query").Bool() {
			t.Errorf("%s lost the escaped mount or hidden-query indicator", name)
		}
	}
	if initial[1].Get("endpoint").Text() != mount || initial[1].Get("has_query").Bool() {
		t.Error("escaped question mark in the mount was treated as a query")
	}
	if admission.Get("primary").Text() != mount || fallback.Get("active_relays").Elements()[0].Text() != mount ||
		fallback.Get("next_relays").Elements()[0].Text() != mount {
		t.Error("route lists or primary relay lost the query-free mount")
	}
	for _, payload := range []diagnostics.Value{plan, admission, fallback, attempt} {
		data, err := payload.MarshalJSON()
		if err != nil || strings.Contains(string(data), "private-") {
			t.Errorf("relay diagnostics exposed a routing query or failed to encode: %s (%v)", data, err)
		}
	}
}
