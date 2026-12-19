package networkcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/engine/networkdoctor"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/internal/platformsetup"
)

type offlineHost struct{}

func (offlineHost) Snapshot(context.Context) (networkstate.State, error) {
	return networkstate.State{}, nil
}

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
		runner := Runner{Setup: service, Output: &human, JSONOutput: &output, Doctor: networkdoctor.Doctor{
			Source: offlineHost{}, Settings: func() (relayconfig.Config, error) {
				loads++
				return relayconfig.Config{}, nil
			},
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

func TestDoctorProbeFailsBeforeNetworkOnUnreadableSettings(t *testing.T) {
	var output bytes.Buffer
	runner := Runner{JSONOutput: &output, Doctor: networkdoctor.Doctor{
		Source: offlineHost{}, Settings: func() (relayconfig.Config, error) { return relayconfig.Config{}, errors.New("private path") },
	}}
	code := runner.Run(t.Context(), "doctor", []string{"network", "--probe", "--json"})
	if code != command.ExitFailure || !json.Valid(output.Bytes()) || bytes.Contains(output.Bytes(), []byte("private path")) {
		t.Fatal(code, output.String())
	}
}
