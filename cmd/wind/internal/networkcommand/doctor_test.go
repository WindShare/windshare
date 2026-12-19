package networkcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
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

func TestDoctorExitStatusPreservesIndependentChecks(t *testing.T) {
	for _, tc := range []struct {
		status networkdoctor.Status
		reason networkdoctor.Reason
		code   command.ExitCode
	}{
		{networkdoctor.InspectionError, networkdoctor.TrustStateInvalid, command.ExitFailure},
		{networkdoctor.InspectionError, networkdoctor.TrustStateUnreadable, command.ExitFailure},
		{networkdoctor.Failed, networkdoctor.DirectoryRefreshFailed, command.ExitOK},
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
