package networkcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/internal/platformsetup"
)

type recordedLines []string

func (output *recordedLines) WriteLines(lines ...string) {
	*output = append(*output, lines...)
}

type fakeService struct {
	checks, setups, skips int
	elevation             bool
	action                platformsetup.RuleAction
	report                platformsetup.Report
	operation             platformsetup.Operation
	skipErr               error
	supportsSetup         bool
}

func (service *fakeService) InspectRules(context.Context) *platformsetup.Report {
	service.checks++
	return &service.report
}
func (service *fakeService) Setup(_ context.Context, action platformsetup.RuleAction, elevation bool) (platformsetup.Operation, platformsetup.Report) {
	service.setups++
	service.action, service.elevation = action, elevation
	return service.operation, service.report
}
func (service *fakeService) Skip() error         { service.skips++; return service.skipErr }
func (service *fakeService) SupportsSetup() bool { return service.supportsSetup }

func TestCommandsKeepReadingPreferenceAndMutationIndependent(t *testing.T) {
	for _, test := range []struct {
		command               string
		args                  []string
		checks, setups, skips int
		elevation             bool
		action                platformsetup.RuleAction
		code                  command.ExitCode
	}{
		{"doctor", []string{"network"}, 1, 0, 0, false, 0, command.ExitOK},
		{"doctor", []string{"network", "--json"}, 1, 0, 0, false, 0, command.ExitOK},
		{"setup", []string{"network"}, 0, 1, 0, true, platformsetup.RestoreRules, command.ExitOK},
		{"setup", []string{"network", "--non-interactive"}, 0, 1, 0, false, platformsetup.RestoreRules, command.ExitOK},
		{"setup", []string{"network", "--json"}, 0, 1, 0, false, platformsetup.RestoreRules, command.ExitOK},
		{"setup", []string{"network", "--remove"}, 0, 1, 0, true, platformsetup.RemoveRules, command.ExitOK},
		{"setup", []string{"network", "--skip"}, 0, 0, 1, false, 0, command.ExitOK},
		{"setup", []string{"network", "--skip", "--json"}, 0, 0, 1, false, 0, command.ExitOK},
		{"setup", []string{"network", "--skip", "--remove"}, 0, 0, 0, false, 0, command.ExitUsage},
		{"doctor", []string{"network", "--skip"}, 0, 0, 0, false, 0, command.ExitUsage},
		{"doctor", []string{"network", "extra"}, 0, 0, 0, false, 0, command.ExitUsage},
		{"doctor", []string{"--help"}, 0, 0, 0, false, 0, command.ExitOK},
		{"doctor", []string{"help"}, 0, 0, 0, false, 0, command.ExitOK},
		{"setup", []string{"--help"}, 0, 0, 0, false, 0, command.ExitOK},
		{"setup", []string{"help"}, 0, 0, 0, false, 0, command.ExitOK},
		{"setup", []string{"network", "--help"}, 0, 0, 0, false, 0, command.ExitOK},
		{"setup", nil, 0, 0, 0, false, 0, command.ExitUsage},
	} {
		service := &fakeService{supportsSetup: true, operation: platformsetup.Operation{State: platformsetup.RulesApplied}}
		runner := Runner{Setup: service, InspectRules: service.InspectRules, Output: &recordedLines{}, JSONOutput: io.Discard, Interactive: func() bool { return true }}
		code := runner.Run(t.Context(), test.command, test.args)
		if code != test.code || service.checks != test.checks || service.setups != test.setups || service.skips != test.skips || service.elevation != test.elevation || service.action != test.action {
			t.Fatalf("%s %v: code=%d, service=%+v", test.command, test.args, code, service)
		}
	}
}

func TestCommandFailuresRemainSeparateFromPolicyVerdicts(t *testing.T) {
	for _, state := range []platformsetup.OperationState{platformsetup.AuthorizationDeclined, platformsetup.PermissionRequired, platformsetup.OperationFailed, platformsetup.RulesPartial, platformsetup.OperationUnknown, platformsetup.OperationUnsupported} {
		service := &fakeService{supportsSetup: state != platformsetup.OperationUnsupported, operation: platformsetup.Operation{State: state, Detail: "failure"}}
		runner := Runner{Setup: service, InspectRules: service.InspectRules, Output: &recordedLines{}}
		if code := runner.Run(t.Context(), "setup", []string{"network"}); code != command.ExitFailure || service.elevation {
			t.Fatal(state, code)
		}
	}
	for _, report := range []platformsetup.Report{{InspectionError: "read failed"}, {PreferenceError: "unreadable"}} {
		runner := Runner{InspectRules: (&fakeService{report: report}).InspectRules, Output: &recordedLines{}}
		if code := runner.Run(t.Context(), "doctor", []string{"network"}); code != command.ExitFailure {
			t.Fatal(code)
		}
	}
	runner := Runner{Setup: &fakeService{skipErr: errors.New("disk full")}, Output: &recordedLines{}}
	if code := runner.Run(t.Context(), "setup", []string{"network", "--skip"}); code != command.ExitFailure {
		t.Fatal(code)
	}
}

func TestJSONReportPreservesEvidenceOnItsOwnStream(t *testing.T) {
	var human recordedLines
	var machine bytes.Buffer
	service := &fakeService{report: platformsetup.Report{Executable: "wind.exe", Preference: platformsetup.Preference{Choice: platformsetup.Skip}, Findings: []platformsetup.Finding{{
		Network: platformsetup.Network{Interface: "Wi-Fi", Profile: platformsetup.Private}, Protocol: platformsetup.UDP,
		Status: platformsetup.PolicyRestricted, Reason: platformsetup.ExplicitBlock,
		Rules: []platformsetup.Rule{{Name: "company policy", Action: platformsetup.Block}},
	}}}}
	runner := Runner{Setup: service, InspectRules: service.InspectRules, Output: &human, JSONOutput: &machine}
	if code := runner.Run(t.Context(), "doctor", []string{"network", "--json"}); code != command.ExitOK {
		t.Fatal(code)
	}
	var report jsonReport
	if err := json.Unmarshal(machine.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(human) != 0 || report.Choice != "skip" || report.Scope != platformsetup.InspectionScope || len(report.Findings) != 1 || report.Findings[0].SuggestSetup || len(report.Findings[0].Rules) != 1 {
		t.Fatal(human, machine.String())
	}
}

func TestCIAndRedirectedStreamsNeverAuthorizeElevation(t *testing.T) {
	t.Setenv("CI", "true")
	if IsInteractive(&bytes.Buffer{}, &bytes.Buffer{}) {
		t.Fatal("CI was interactive")
	}
	t.Setenv("CI", "false")
	if IsInteractive(&bytes.Buffer{}, &bytes.Buffer{}) {
		t.Fatal("redirected streams were interactive")
	}
}

func TestNetworkCommandReportsActionableParseDiagnostics(t *testing.T) {
	tests := []struct {
		name string
		cmd  string
		args []string
		want string
	}{
		{"unknown target", "doctor", []string{"firewall"}, `doctor: unknown target "firewall"`},
		{"unknown option", "doctor", []string{"network", "--skip"}, `doctor network: unknown option "--skip"`},
		{"unexpected positional", "doctor", []string{"network", "extra"}, `doctor network: unexpected positional argument "extra"`},
		{"conflicting setup flags", "setup", []string{"network", "--skip", "--remove"}, "setup network: --skip and --remove cannot be used together"},
		{"invalid json flag", "doctor", []string{"network", "--json=maybe"}, "doctor network: --json requires a boolean value (true or false)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var lines recordedLines
			runner := Runner{Setup: &fakeService{}, Output: &lines}
			if code := runner.Run(t.Context(), tc.cmd, tc.args); code != command.ExitUsage {
				t.Fatalf("code=%d lines=%q", code, lines)
			}
			joined := strings.Join(lines, "\n")
			if !strings.Contains(joined, tc.want) || !strings.Contains(joined, "Usage:") {
				t.Fatalf("output=%q want=%q", joined, tc.want)
			}
		})
	}
}

type failingWriter struct {
	err error
}

func (writer failingWriter) Write([]byte) (int, error) {
	return 0, writer.err
}

func TestNetworkJSONFailsClosedOnUnavailableOrFailingOutput(t *testing.T) {
	t.Run("nil JSONOutput fails before inspecting or mutating service", func(t *testing.T) {
		for _, tc := range []struct {
			cmd  string
			args []string
			want string
		}{
			{"doctor", []string{"network", "--json"}, "doctor network: output writer is unavailable"},
			{"setup", []string{"network", "--json"}, "setup network: output writer is unavailable"},
			{"setup", []string{"network", "--skip", "--json"}, "setup network: output writer is unavailable"},
		} {
			t.Run(tc.cmd+"/"+strings.Join(tc.args, "_"), func(t *testing.T) {
				var human recordedLines
				service := &fakeService{supportsSetup: true, operation: platformsetup.Operation{State: platformsetup.RulesApplied}}
				runner := Runner{Setup: service, InspectRules: service.InspectRules, Output: &human}
				if code := runner.Run(t.Context(), tc.cmd, tc.args); code != command.ExitFailure {
					t.Fatalf("code=%d want=%d output=%q", code, command.ExitFailure, human)
				}
				if service.checks != 0 || service.setups != 0 || service.skips != 0 {
					t.Fatalf("service was invoked despite nil JSONOutput: %+v", service)
				}
				if !strings.Contains(strings.Join(human, "\n"), tc.want) {
					t.Fatalf("output=%q want=%q", human, tc.want)
				}
			})
		}
	})

	t.Run("write failure surfaces diagnostic and exits with failure", func(t *testing.T) {
		for _, tc := range []struct {
			cmd  string
			args []string
			want string
		}{
			{"doctor", []string{"network", "--json"}, "doctor network: write output: broken pipe"},
			{"setup", []string{"network", "--json"}, "setup network: write output: broken pipe"},
			{"setup", []string{"network", "--skip", "--json"}, "setup network: write output: broken pipe"},
		} {
			t.Run(tc.cmd+"/"+strings.Join(tc.args, "_"), func(t *testing.T) {
				var human recordedLines
				service := &fakeService{supportsSetup: true, operation: platformsetup.Operation{State: platformsetup.RulesApplied}}
				runner := Runner{
					Setup: service, InspectRules: service.InspectRules,
					Output:     &human,
					JSONOutput: failingWriter{err: errors.New("broken pipe")},
				}
				if code := runner.Run(t.Context(), tc.cmd, tc.args); code != command.ExitFailure {
					t.Fatalf("code=%d want=%d output=%q", code, command.ExitFailure, human)
				}
				if !strings.Contains(strings.Join(human, "\n"), tc.want) {
					t.Fatalf("output=%q want=%q", human, tc.want)
				}
			})
		}
	})

	t.Run("skip JSON preserves wire shape", func(t *testing.T) {
		var human recordedLines
		var machine bytes.Buffer
		service := &fakeService{}
		runner := Runner{Setup: service, InspectRules: service.InspectRules, Output: &human, JSONOutput: &machine}
		if code := runner.Run(t.Context(), "setup", []string{"network", "--skip", "--json"}); code != command.ExitOK {
			t.Fatalf("code=%d human=%q", code, human)
		}
		if got, want := machine.String(), "{\"choice\":\"skip\"}\n"; got != want || len(human) != 0 {
			t.Fatalf("machine=%q want=%q human=%q", got, want, human)
		}
	})
}
