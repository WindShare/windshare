package platformsetup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsAdapterSeparatesElevationAndRuleOutcomes(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "wind.exe")
	if err := os.WriteFile(executable, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name           string
		admin, consent bool
		action         RuleAction
		output         string
		runErr         error
		want           OperationState
	}{
		{"unattended standard user", false, false, RestoreRules, "", nil, PermissionRequired},
		{"unattended administrator", true, false, RestoreRules, `{"Code":0,"Changed":true}`, nil, RulesApplied},
		{"interactive standard user", false, true, RestoreRules, `{"Code":0,"Changed":true}`, nil, RulesApplied},
		{"UAC cancel", false, true, RestoreRules, `{"Code":1223}`, nil, AuthorizationDeclined},
		{"access denied", true, false, RestoreRules, `{"Code":5}`, errors.New("exit 5"), PermissionRequired},
		{"ownership conflict", true, false, RestoreRules, `{"Code":10}`, errors.New("exit 10"), OperationFailed},
		{"writer failure", true, false, RestoreRules, `{"Code":1,"Detail":"policy denied"}`, errors.New("exit 1"), OperationFailed},
		{"remove", true, false, RemoveRules, `{"Code":0,"Changed":true}`, nil, RulesRemoved},
		{"no changes", true, false, AddMissingRules, `{"Code":0,"Changed":false}`, nil, RulesUnchanged},
		{"elevated add", false, true, AddMissingRules, `{"Code":0,"Changed":true}`, nil, RulesApplied},
		{"partial", true, false, RestoreRules, `{"Code":1,"Changed":true,"Detail":"write failed"}`, errors.New("exit 1"), RulesPartial},
		{"missing change result", true, false, RestoreRules, `{"Code":0}`, nil, OperationUnknown},
		{"bad response", true, false, RestoreRules, `bad json`, nil, OperationUnknown},
		{"missing result", true, false, RestoreRules, `{}`, nil, OperationUnknown},
		{"lost reply", false, true, RemoveRules, `{"Code":null,"Detail":"lost connection"}`, nil, OperationUnknown},
		{"failed process with success output", true, false, RestoreRules, `{"Code":0,"Changed":true}`, errors.New("process failure"), OperationUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			runs := 0
			platform := windowsPlatform{isElevated: func() bool { return test.admin }, run: func(_ context.Context, script string) ([]byte, error) {
				runs++
				elevated := strings.Contains(script, elevateScript)
				if elevated != (!test.admin && test.consent) {
					t.Fatal("unexpected elevation")
				}
				if len(encodePowerShell(script)) > 30000 {
					t.Fatal("script exceeds Windows command line capacity")
				}
				return []byte(test.output), test.runErr
			}}
			got := platform.Apply(t.Context(), executable, test.action, test.consent)
			if got.State != test.want || runs == 0 && (test.admin || test.consent) {
				t.Fatal(got, runs)
			}
		})
	}
	platform := nativePlatform()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := platform.Apply(ctx, executable, RestoreRules, true); got.State != OperationFailed {
		t.Fatal(got)
	}
	if got := platform.Apply(t.Context(), executable, RuleAction(255), false); got.State != OperationFailed {
		t.Fatal(got)
	}
	if got := platform.Apply(t.Context(), "missing.exe", RestoreRules, false); got.State != OperationFailed {
		t.Fatal(got)
	}
}

func TestWindowsAdapterRejectsUnreadablePolicy(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{`bad json`, `{}`, `{"Networks":[],"Profiles":[],"Rules":[]}`} {
		platform := windowsPlatform{run: func(context.Context, string) ([]byte, error) { return []byte(output), nil }}
		_, err := platform.Inspect(t.Context(), executable)
		if (err != nil) != (output == "bad json" || output == "{}") {
			t.Fatal(output, err)
		}
	}
	platform := windowsPlatform{run: func(context.Context, string) ([]byte, error) { return nil, errors.New("read denied") }}
	if _, err := platform.Inspect(t.Context(), executable); err == nil {
		t.Fatal("read failure discarded")
	}
	if _, err := platform.Inspect(t.Context(), "missing.exe"); err == nil {
		t.Fatal("path failure discarded")
	}
}

func TestElevationWrapperPropagatesCancellation(t *testing.T) {
	for _, test := range []struct {
		start string
		code  int
	}{
		{`{ throw [Reflection.TargetInvocationException]::new([ComponentModel.Win32Exception]::new(1223)) }`, 1223},
		{`{ throw 'start failed' }`, 1},
		// Exercise the real .NET exception chain without opening an elevation prompt.
		{`{ param($Info)
    $Info.Verb = 'open'
    $Info.FileName = Join-Path $PSHOME 'windshare-missing-test-writer.exe'
    [Diagnostics.Process]::Start($Info)
}`, 2},
	} {
		output, err := runPowerShell(t.Context(), elevatedRuleScript("exit 1")+" -StartWriter "+test.start)
		var result struct{ Code int }
		if err != nil || json.Unmarshal(output, &result) != nil || result.Code != test.code {
			t.Fatal(string(output), err)
		}
	}
}

func TestElevatedResultPipePreservesRuleFailureDetails(t *testing.T) {
	// The real parent/child pipe is exercised, but this launcher strips RunAs and
	// every child firewall cmdlet is replaced with the fake rule implementation.
	const launcher = ` -StartWriter {
    param($Info)
    if ($Info.Verb -ne 'runas' -or $Info.WindowStyle -ne 'Hidden' -or -not $Info.UseShellExecute) { throw 'Bad elevation scope.' }
    $Info.Verb = 'open'
    [Diagnostics.Process]::Start($Info)
}`
	const failWrite = `
Import-Module Microsoft.PowerShell.Management, Microsoft.PowerShell.Utility -ErrorAction Stop
$PSModuleAutoLoadingPreference = 'None'
function Get-NetFirewallRule {}
function Get-NetFirewallApplicationFilter {}
function New-NetFirewallRule { throw 'Injected rule write failure.' }
`
	child := failWrite + ruleScript(testRuleExecutable(t), AddMissingRules)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	output, err := runPowerShell(ctx, elevatedRuleScript(child)+launcher)
	var result struct {
		Code   int
		Detail string
	}
	if err != nil || json.Unmarshal(output, &result) != nil || result.Code != 1 || result.Detail != "Injected rule write failure." {
		t.Fatal(string(output), err)
	}
}

func TestElevationReportsEarlyWriterExit(t *testing.T) {
	// A successful exit alone says nothing about the changes made.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const launch = ` -StartWriter {
    param($Info)
    $Info.Verb = 'open'
    [Diagnostics.Process]::Start($Info)
}`
	output, err := runPowerShell(ctx, elevatedRuleScript("exit 0")+launch)
	var result struct {
		Code   *int
		Detail string
	}
	if err != nil || json.Unmarshal(output, &result) != nil || result.Code != nil || !strings.Contains(result.Detail, "exit 0") {
		t.Fatal(string(output), err)
	}
}
