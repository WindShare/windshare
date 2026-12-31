package networkcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine/networkdoctor"
	"github.com/windshare/windshare/internal/firewall"
	"github.com/windshare/windshare/internal/platformsetup"
)

func TestDoctorProbeIsExplicitAndNeverConfiguresTheHost(t *testing.T) {
	for _, tc := range []struct {
		operation string
		args      []string
		code      command.ExitCode
		reads     int
	}{
		{"doctor", []string{"network", "--json"}, command.ExitOK, 0},
		{"doctor", []string{"network", "--probe=false", "--json"}, command.ExitOK, 0},
		{"doctor", []string{"network", "--probe", "--help"}, command.ExitOK, 0},
		{"doctor", []string{"network", "--probe", "--remove"}, command.ExitUsage, 0},
		{"setup", []string{"network", "--probe"}, command.ExitUsage, 0},
		{"setup", []string{"network", "--redact"}, command.ExitUsage, 0},
		{"doctor", []string{"network", "--redact", "--json"}, command.ExitOK, 0},
		{"doctor", []string{"network", "--probe", "--json"}, command.ExitOK, 1},
	} {
		var output bytes.Buffer
		var human recordedLines
		service := &fakeService{supportsSetup: true}
		loads := 0
		runner := Runner{Setup: service, Output: &human, JSONOutput: &output, Diagnose: func(_ context.Context, active bool) networkdoctor.Report {
			r := networkdoctor.Report{Active: active}
			if active {
				loads++
				r.Checks = []networkdoctor.Check{{Kind: networkdoctor.Relay, Status: networkdoctor.Failed, Reason: networkdoctor.TimedOut}}
			}
			return r
		}, InspectManagers: func(context.Context) []firewall.Manager {
			return []firewall.Manager{{Name: firewall.UFW, State: "active"}}
		}, InspectRules: func(context.Context) *platformsetup.Report { return nil }}
		code := runner.Run(t.Context(), tc.operation, tc.args)
		if code != tc.code || loads != tc.reads || service.setups+service.skips != 0 {
			t.Fatalf("%v: code=%v loads=%d service=%+v", tc.args, code, loads, service)
		}
		if !slices.Contains(tc.args, "--json") {
			continue
		}
		var report struct {
			Network  networkdoctor.Report `json:"network"`
			Firewall []any                `json:"firewall"`
			Findings json.RawMessage      `json:"findings"`
		}
		if len(human) != 0 || json.Unmarshal(output.Bytes(), &report) != nil || len(report.Firewall) == 0 || report.Findings != nil {
			t.Fatalf("unexpected doctor output: %s / %v", output.String(), human)
		}
		if report.Network.Active != (tc.reads > 0) || (len(report.Network.Checks) > 0) != report.Network.Active {
			t.Fatal(report)
		}
	}
}

func TestDoctorRedactionPreservesEvidenceWithoutHostIdentifiers(t *testing.T) {
	ip := netip.MustParseAddr("2001:db8::37")
	const stunLocal = "2001:db8::38"
	const private = "identifying-detail"
	network := networkdoctor.Report{Active: true, RelayScope: networkdoctor.SavedAndInitialOfficial,
		Addresses: []networkdoctor.Address{{Index: 4444, IP: ip, Interface: private, DefaultRoute: true}},
		Checks: []networkdoctor.Check{{Kind: networkdoctor.STUN, Local: stunLocal, Target: private, Status: networkdoctor.Passed, DurationMS: 14},
			{Kind: networkdoctor.Relay, Source: networkdoctor.SavedRelay, ProfileNumber: 2, Target: private, Status: networkdoctor.Failed, Reason: networkdoctor.TimedOut},
			{Kind: networkdoctor.Relay, Source: networkdoctor.OfficialRelay, Target: private, Status: networkdoctor.Failed, Reason: networkdoctor.ProxyAuth, ProxyStatus: http.StatusProxyAuthRequired}}}
	rules := &platformsetup.Report{Executable: private, Preference: platformsetup.Preference{Executable: private},
		InspectionError: private, PreferenceError: private, Findings: []platformsetup.Finding{{
			Network: platformsetup.Network{Interface: private}, Rules: []platformsetup.Rule{{Name: private, Restrictions: private}},
		}}}
	for _, asJSON := range []bool{false, true} {
		var output bytes.Buffer
		var human recordedLines
		runner := Runner{Output: &human, JSONOutput: &output,
			Diagnose:     func(context.Context, bool) networkdoctor.Report { return network },
			InspectRules: func(context.Context) *platformsetup.Report { return rules }}
		args := []string{"network", "--probe", "--redact"}
		if asJSON {
			args = append(args, "--json")
		}
		if code := runner.Run(t.Context(), "doctor", args); code != command.ExitFailure {
			t.Fatalf("lost Windows inspection failure: %v", code)
		}
		all := output.String() + strings.Join(human, "\n")
		if all == "" || strings.Contains(all, private) || strings.Contains(all, ip.String()) || strings.Contains(all, stunLocal) || strings.Contains(all, "4444") {
			t.Fatalf("empty report or exposed host identifiers (json=%v)", asJSON)
		}
		if asJSON {
			var result struct {
				Redacted        bool        `json:"redacted"`
				Network         networkView `json:"network"`
				InspectionError string      `json:"inspection_error"`
				PreferenceError string      `json:"preference_error"`
			}
			if err := json.Unmarshal(output.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			n := result.Network
			if !result.Redacted || result.InspectionError == "" || result.PreferenceError == "" ||
				n.RelayScope != network.RelayScope || len(n.Addresses) != 1 || !n.Addresses[0].DefaultRoute ||
				len(n.Checks) != 3 || n.Checks[0].Family != "IPv6" || n.Checks[0].DurationMS != 14 ||
				n.Checks[1].ProfileNumber != 2 || n.Checks[1].Reason != networkdoctor.TimedOut {
				t.Fatalf("lost diagnostic evidence: %+v", result)
			}
			if c := n.Checks[2]; c.Reason != "proxy_auth" || c.ProxyStatus != http.StatusProxyAuthRequired || c.HTTPStatus != 0 {
				t.Fatalf("lost proxy attribution: %+v", c)
			}
		} else if !strings.Contains(all, "407") || !strings.Contains(all, "proxy") || !strings.Contains(all, "credentials") {
			t.Fatal("missing proxy authentication guidance")
		}
	}
	if network.Checks[0].Target != private || rules.Findings[0].Rules[0].Name != private || rules.Findings[0].Network.Interface != private {
		t.Fatal("redaction mutated the inspection results")
	}
}

func TestDoctorExitStatusPreservesIndependentChecks(t *testing.T) {
	for _, tc := range []struct {
		status networkdoctor.Status
		reason networkdoctor.Reason
		code   command.ExitCode
	}{
		{networkdoctor.InspectionError, networkdoctor.TrustStateInvalid, command.ExitFailure},
		{networkdoctor.InspectionError, networkdoctor.TrustStateUnreadable, command.ExitFailure},
		{networkdoctor.Failed, networkdoctor.DirectoryRefreshFailed, command.ExitOK},
		{networkdoctor.Failed, networkdoctor.ProxyAuth, command.ExitOK},
	} {
		var output bytes.Buffer
		runner := Runner{JSONOutput: &output, Diagnose: func(context.Context, bool) networkdoctor.Report {
			return networkdoctor.Report{Active: true, Checks: []networkdoctor.Check{
				{Kind: networkdoctor.Directory, Status: tc.status, Reason: tc.reason},
				{Kind: networkdoctor.UDP, Status: networkdoctor.Passed},
			}}
		}}
		code := runner.Run(t.Context(), "doctor", []string{"network", "--probe", "--json"})
		var result struct {
			Network networkdoctor.Report `json:"network"`
		}
		if code != tc.code || json.Unmarshal(output.Bytes(), &result) != nil || len(result.Network.Checks) != 2 || result.Network.Checks[0].Reason != tc.reason {
			t.Fatal(tc, code, output.String())
		}
	}
}
