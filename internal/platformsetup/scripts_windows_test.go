package platformsetup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func quotePowerShell(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

// Production packs combined writer scripts before passing them over a Windows
// command line. Mirror that here so test mocks stay well under CreateProcess's
// 32 KiB limit regardless of TEMP path length.
func runPackedPowerShell(ctx context.Context, script string) ([]byte, error) {
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	_, _ = writer.Write([]byte(script))
	_ = writer.Close()
	bootstrap := "$s=[IO.StreamReader]::new([IO.Compression.GZipStream]::new(" +
		"[IO.MemoryStream]::new([Convert]::FromBase64String('" +
		base64.StdEncoding.EncodeToString(packed.Bytes()) +
		"')),[IO.Compression.CompressionMode]::Decompress));try{$c=$s.ReadToEnd()}finally{$s.Dispose()};&([scriptblock]::Create($c))"
	return runPowerShell(ctx, bootstrap)
}

func testRuleExecutable(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Wind's ‘$app’ [preview].exe")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Production callers always pass the canonical long path; Windows runners
	// may point TEMP at an 8.3 parent component such as RUNNER~1.
	canonical, err := longInstallationPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func shortPathName(t *testing.T, path string) string {
	t.Helper()
	input, err := windows.UTF16FromString(path)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]uint16, len(input))
	for {
		size, err := windows.GetShortPathName(&input[0], &buffer[0], uint32(len(buffer)))
		if err != nil {
			t.Fatal(err)
		}
		if size < uint32(len(buffer)) {
			return windows.UTF16ToString(buffer[:size])
		}
		buffer = make([]uint16, size)
	}
}

func ruleIdentity(path string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(path)))
	return hex.EncodeToString(sum[:8])
}

// Desktop Setup owns add-missing. Exercise its shared scripts here without
// treating a preserved external rule as a completed CLI setup.
func desktopAddMissingScript(executable string) string {
	return executableBinding(executable) + "$RuleAction = 'add-missing'\n" + inboundScript + "\n" + rulesScript
}

// These subprocess tests shadow every firewall command. They exercise the shipped
// scripts and PowerShell's actual quoting/JSON behavior without changing host policy.
func TestWindowsOwnedRuleWriter(t *testing.T) {
	installed := testRuleExecutable(t)
	missing := installed + ".missing"
	addMissing := desktopAddMissingScript(installed)
	restore := ruleScript(installed, RestoreRules)
	remove := ruleScript(missing, RemoveRules)
	for _, test := range []struct {
		scenario    string
		script      string
		code        int
		mutations   string
		ownedBefore int
		detail      string
	}{
		{"new", addMissing, 0, "+UDP +TCP", 0, ""},
		{"uninstalled", desktopAddMissingScript(missing), 2, "", 0, "no longer available"},
		{"expired-after-udp", addMissing, 1460, "+UDP", 0, "operation expired"},
		{"existing", addMissing, 0, "", 2, ""},
		{"missing-tcp", addMissing, 0, "+TCP", 1, ""},
		{"external-udp", addMissing, 0, "+TCP", 0, ""},
		{"external-tcp-block", addMissing, 0, "+UDP", 0, ""},
		{"external-any", addMissing, 0, "", 0, ""},
		{"owned-udp-external-tcp", addMissing, 0, "", 1, ""},
		{"external-unrelated", addMissing, 0, "+UDP +TCP", 0, ""},
		{"external-read-error", addMissing, 1, "", 0, "Cannot read application policy."},
		{"external-missing-port", addMissing, 1, "", 0, "Missing or ambiguous protocol filter."},
		{"restore", restore, 0, "-UDP +UDP -TCP +TCP", 2, ""},
		{"expired-during-restore", restore, 1460, "-UDP +UDP", 2, "operation expired"},
		{"remove", remove, 0, "-UDP -TCP", 2, ""},
		{"expired-during-remove", remove, 1460, "-UDP", 2, "operation expired"},
		{"conflict", restore, 10, "", 1, "Firewall rule ownership conflict."},
		{"failure", addMissing, 1, "", 1, "Injected rule write failure."},
		{"partial", addMissing, 1, "+UDP", 0, "Injected rule write failure."},
		{"read-error", addMissing, 1, "", 0, "Policy unavailable."},
	} {
		t.Run(test.scenario, func(t *testing.T) {
			t.Parallel()
			log := filepath.Join(t.TempDir(), "calls.jsonl")
			prefix := "$CallLog = " + quotePowerShell(log) + "\n$Scenario = " + quotePowerShell(test.scenario) + "\n" + fakeRuleCommands
			output, runErr := runPackedPowerShell(t.Context(), prefix+test.script)
			var result struct {
				Code        int
				Changed     *bool
				OwnedBefore int
				Detail      string
			}
			if err := json.Unmarshal(output, &result); err != nil {
				t.Fatal(string(output), err, runErr)
			}
			if result.Code != test.code || (runErr != nil) != (test.code != 0) {
				t.Fatal(result, runErr)
			}
			if test.code == 0 {
				if result.Detail != "" {
					t.Fatalf("unexpected detail on success: %s", output)
				}
			} else if test.detail == "" || !strings.Contains(result.Detail, test.detail) {
				t.Fatalf("detail %q does not contain %q (receipt %s)", result.Detail, test.detail, output)
			}
			got := recordedMutations(t, log, installed)
			if got != test.mutations || result.Changed == nil || *result.Changed != (got != "") {
				t.Fatalf("mutations %q, want %q, receipt %s", got, test.mutations, output)
			}
			if result.OwnedBefore != test.ownedBefore {
				t.Fatalf("expected %d owned rules before setup, got %s", test.ownedBefore, output)
			}
		})
	}
}

// Desktop Setup invokes rules.ps1 directly from the installation directory.
// Verify 8.3 short paths resolve to the canonical long identity regardless of
// host TEMP, including inspect/remove when the executable is already absent.
func TestWindowsOwnedRuleWriterCanonicalizesShortPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "WindShare Desktop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "Wind's ‘$app’ [preview].exe")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	canonical, err := longInstallationPath(file)
	if err != nil {
		t.Fatal(err)
	}
	shortFile := shortPathName(t, canonical)
	shortDir := shortPathName(t, filepath.Dir(canonical))
	if strings.EqualFold(shortFile, canonical) || strings.EqualFold(shortDir, filepath.Dir(canonical)) {
		t.Skip("volume does not assign 8.3 short names")
	}
	canonicalMissing := canonical + ".missing"
	shortMissing := filepath.Join(shortDir, filepath.Base(canonicalMissing))

	expectedBinding := func(program string) string {
		return "$ExpectedProgram = [Text.Encoding]::Unicode.GetString([Convert]::FromBase64String('" +
			encodePowerShell(program) + "'))\n$ExpectedIdentity = " + quotePowerShell(ruleIdentity(program)) + "\n"
	}

	for _, test := range []struct {
		name        string
		scenario    string
		script      string
		expected    string
		mutations   string
		ownedBefore int
	}{
		{"add-missing-short-path", "external-udp", desktopAddMissingScript(shortFile), canonical, "+TCP", 0},
		{"restore-short-path", "restore", ruleScript(shortFile, RestoreRules), canonical, "-UDP +UDP -TCP +TCP", 2},
		{"remove-absent-under-short-dir", "remove", ruleScript(shortMissing, RemoveRules), canonicalMissing, "-UDP -TCP", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			log := filepath.Join(t.TempDir(), "calls.jsonl")
			prefix := "$CallLog = " + quotePowerShell(log) + "\n$Scenario = " + quotePowerShell(test.scenario) + "\n" +
				expectedBinding(test.expected) + fakeRuleCommands
			output, runErr := runPackedPowerShell(t.Context(), prefix+test.script)
			if runErr != nil {
				t.Fatal(string(output), runErr)
			}
			var result struct {
				Code        int
				Changed     *bool
				OwnedBefore int
				Detail      string
			}
			if err := json.Unmarshal(output, &result); err != nil {
				t.Fatal(string(output), err)
			}
			if result.Code != 0 || result.Detail != "" || result.OwnedBefore != test.ownedBefore {
				t.Fatalf("unexpected receipt: %s", output)
			}
			got := recordedMutations(t, log, test.expected)
			if got != test.mutations || result.Changed == nil || !*result.Changed {
				t.Fatalf("mutations %q, want %q, receipt %s", got, test.mutations, output)
			}
		})
	}

	t.Run("inspect-absent-under-short-dir", func(t *testing.T) {
		t.Parallel()
		prefix := "$Scenario = 'existing'\n" + expectedBinding(canonicalMissing) + fakeRuleCommands
		script := executableBinding(shortMissing) + "$RuleAction = 'inspect'\n" + rulesScript
		output, err := runPackedPowerShell(t.Context(), prefix+script)
		if err != nil {
			t.Fatal(string(output), err)
		}
		if strings.TrimSpace(string(output)) != "True" {
			t.Fatalf("expected owned rules to match canonical long path, got %q", string(output))
		}
	})
}

func recordedMutations(t *testing.T, log, executable string) string {
	t.Helper()
	calls, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var mutations []string
	for line := range strings.SplitSeq(strings.TrimPrefix(string(calls), "\ufeff"), "\n") {
		if line == "" {
			continue
		}
		var call struct{ Action, Name, Program, Protocol, Profile, Group, Direction, Enabled, Operation string }
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatal(err)
		}
		if call.Operation == "remove" {
			mutations = append(mutations, "-"+call.Protocol)
			continue
		}
		expectedName := "WindShare-" + ruleIdentity(executable) + "-" + call.Protocol
		if call.Name != expectedName || call.Program != executable || call.Action != "Allow" || call.Profile != "Any" ||
			call.Group != "WindShare installation" || call.Direction != "Inbound" || call.Enabled != "True" {
			t.Fatal(call)
		}
		mutations = append(mutations, "+"+call.Protocol)
	}
	return strings.Join(mutations, " ")
}

const fakeRuleCommands = `
# Loading NetSecurity for one missing mock would replace the other fake commands.
Import-Module Microsoft.PowerShell.Management, Microsoft.PowerShell.Utility -ErrorAction Stop
$PSModuleAutoLoadingPreference = 'None'
function Get-ExpectedProgram {
    if (Test-Path variable:ExpectedProgram) { return $ExpectedProgram }
    return $Executable
}
function Get-NetFirewallRule {
    [CmdletBinding()] param($PolicyStore, [string[]]$Name, [Parameter(ValueFromPipeline)]$Application)
    $expectedProgram = Get-ExpectedProgram
    if ($PolicyStore -eq 'ActiveStore') {
        if ($Application.Program -ine $expectedProgram) { throw 'Unexpected application.' }
        return $Application
    }
    if ($PolicyStore -ne 'PersistentStore' -or $Name.Count -ne 2) { throw 'Unexpected rule store.' }
    if (Test-Path variable:ExpectedIdentity) {
        foreach ($protocol in @('UDP', 'TCP')) {
            if ("WindShare-$ExpectedIdentity-$protocol" -notin $Name) { throw 'Unexpected rule identity.' }
        }
    }
    if ($Scenario -eq 'read-error') { Write-Error 'Policy unavailable.'; return }
    if ($Scenario -in 'new','partial','uninstalled','expired-after-udp' -or $Scenario -like 'external-*') { return }
    foreach ($plan in $plans) {
        if ($plan.Name -notin $Name) { throw 'Missing rule identity.' }
        if ($Scenario -in 'missing-tcp','failure','owned-udp-external-tcp' -and $plan.Protocol -eq 'TCP') { continue }
        [pscustomobject]@{ Name = $plan.Name; Protocol = $plan.Protocol; Enabled = 'False'; Profile = 'Private'; Group = $(if ($Scenario -eq 'conflict' -and $plan.Protocol -eq 'TCP') { 'other owner' } else { $ownedGroup }) }
    }
}
function New-TestApplication($Protocol, $Action='Allow', $Direction='Inbound', $Service='Any', $Program=(Get-ExpectedProgram), $Package=$null) {
    [pscustomobject]@{ Name = 'Admin'; Profile = 'Private'; Action = $Action; Program = $Program; Package = $Package;
        Direction = $Direction; Enabled = 'True'; Service = $Service; Protocol = $Protocol }
}
function Get-NetFirewallApplicationFilter {
    [CmdletBinding()] param($PolicyStore, $Program, [Parameter(ValueFromPipeline)]$Rule)
    $expectedProgram = Get-ExpectedProgram
    if ($Rule) { return [pscustomobject]@{ Program = $expectedProgram } }
    if ($PolicyStore -ne 'ActiveStore' -or $Program -cne [WildcardPattern]::Escape($expectedProgram)) { throw 'Unscoped lookup.' }
    switch ($Scenario) {
        'external-udp' { New-TestApplication 17 }
        'external-tcp-block' { New-TestApplication 6 Block }
        'external-any' { New-TestApplication 256 }
        'owned-udp-external-tcp' { New-TestApplication TCP }
        'external-unrelated' {
            New-TestApplication Any -Program 'C:\other\wind.exe'
            New-TestApplication Any -Program 'Any'
            New-TestApplication Any -Package 'Store.App'
            New-TestApplication Any -Direction Outbound
            New-TestApplication Any -Service 'other'
            New-TestApplication ICMPv4
        }
        'external-read-error' { Write-Error 'Cannot read application policy.' -ErrorId AccessDenied }
        'external-missing-port' { New-TestApplication UDP; New-TestApplication TCP }
        { $_ -in 'existing','restore','remove' } { throw 'Unnecessary application lookup.' }
        default { Write-Error 'No matching application.' -ErrorId CmdletizationQuery_NotFound_Program }
    }
}
function Get-NetFirewallServiceFilter {
    process { [pscustomobject]@{ Service = $_.Service } }
}
function Get-NetFirewallPortFilter {
    process {
        if ($Scenario -eq 'external-missing-port' -and $_.Protocol -eq 'TCP') { return }
        [pscustomobject]@{ Protocol = $_.Protocol; LocalPort = '4000' }
    }
}
function Remove-NetFirewallRule {
    [CmdletBinding()] param([Parameter(ValueFromPipeline)]$Rule)
    process {
        if ($Scenario -like 'expired-during-*') { $script:WriterDeadline = [DateTime]::MinValue }
        @{ Operation = 'remove'; Protocol = $Rule.Protocol } | ConvertTo-Json -Compress | Add-Content -Encoding UTF8 -LiteralPath $CallLog
    }
}
function New-NetFirewallRule {
    [CmdletBinding()] param($Name, $DisplayName, $Group, $Program, $Direction, $Action, $Protocol, $Profile, $Enabled, $PolicyStore)
    if ($Scenario -in 'failure','partial' -and $Protocol -eq 'TCP') { throw 'Injected rule write failure.' }
    if ($Scenario -eq 'expired-after-udp') { $script:WriterDeadline = [DateTime]::MinValue }
    @{ Operation = 'create'; Name = $Name; Group = $Group; Program = $Program; Direction = $Direction;
        Action = $Action; Protocol = $Protocol; Profile = $Profile; Enabled = $Enabled } |
        ConvertTo-Json -Compress | Add-Content -Encoding UTF8 -LiteralPath $CallLog
}
`

func TestWindowsPolicyReaderScopesExecutableRules(t *testing.T) {
	output, err := runPowerShell(t.Context(), fakeInspectCommands+"\n$Executable = 'C:\\wind[preview].exe'\n"+inspectScript)
	if err != nil {
		t.Fatal(err, string(output))
	}
	var snapshot Snapshot
	if err := json.Unmarshal(output, &snapshot); err != nil {
		t.Fatal(err, string(output))
	}
	if len(snapshot.Rules) != 2 || len(snapshot.Networks) != 1 {
		t.Fatalf("unexpected scoped snapshot: %+v", snapshot)
	}
	if snapshot.Rules[0].Name != "allow" || snapshot.Rules[0].Conditional || snapshot.Rules[1].Name != "block" || !snapshot.Rules[1].Conditional || snapshot.Rules[1].Restrictions == "" {
		t.Fatal(snapshot.Rules)
	}
	findings := Evaluate(snapshot)
	if findings[0].Status != RuleRestricted || findings[1].Status != RuleMissing || !findings[1].SuggestSetup() {
		t.Fatal(findings)
	}
}

const fakeInspectCommands = `
$FixtureRules = @(
    foreach ($name in @('allow', 'block', 'package', 'service', 'other-program', 'sshd-52222', 'tailscale', 'global-block')) {
        [pscustomobject]@{ Name = $name; InstanceID = $name; Profile = 2; PrimaryStatus = 'OK'; Enabled = 'True'; Direction = 'Inbound';
            Action = $(if ($name -eq 'block') { 'Block' } else { 'Allow' }); PolicyStoreSourceType = 'Local';
            Owner = ''; PackageFamilyName = $(if ($name -eq 'package') { 'Store.App' } else { '' }) }
    }
)
function Get-NetConnectionProfile {
    [CmdletBinding()] param()
    [pscustomobject]@{ InterfaceAlias = 'Wi-Fi'; InterfaceIndex = 1; NetworkCategory = 'Private' }
}
function Get-NetFirewallProfile {
    [CmdletBinding()] param($PolicyStore)
    if ($PolicyStore -ne 'ActiveStore') { throw 'Not resultant policy.' }
    [pscustomobject]@{ Name = 'Private'; Enabled = 'True'; AllowInboundRules = 'True'; AllowLocalFirewallRules = 'True';
        DefaultInboundAction = 'Block'; DisabledInterfaceAliases = @() }
}
function Get-NetFirewallRule {
    [CmdletBinding()] param($PolicyStore, [Parameter(ValueFromPipeline)]$Application)
    process {
        if ($PolicyStore -ne 'ActiveStore' -or $null -eq $Application) { throw 'Unscoped rule query.' }
        if ($Application.Program -ne $Executable) { throw 'Queried another program or global rule.' }
        $FixtureRules | Where-Object { $_.InstanceID -eq $Application.InstanceID }
    }
}
function Get-NetFirewallApplicationFilter {
    [CmdletBinding()] param($PolicyStore, $Program)
    if ($PolicyStore -ne 'ActiveStore' -or $Program -cne [WildcardPattern]::Escape($Executable)) { throw 'Unscoped application query.' }
    foreach ($rule in $FixtureRules) {
        # Deliberately return irrelevant candidates too: the adapter must reject
        # Any even if a provider expands or mishandles the program query.
        $path = if ($rule.Name -eq 'other-program') { 'C:\other.exe' }
            elseif ($rule.Name -in @('sshd-52222', 'tailscale', 'global-block')) { 'Any' } else { $Executable }
        [pscustomobject]@{ InstanceID = $rule.Name; Package = $null; Program = $path }
    }
}
function Get-NetFirewallServiceFilter {
    [CmdletBinding()] param([Parameter(ValueFromPipeline)]$Rule)
    process { [pscustomobject]@{ InstanceID = $Rule.Name; Service = $(if ($Rule.Name -eq 'service') { 'sshd' } else { 'Any' }) } }
}
function Get-NetFirewallPortFilter {
    [CmdletBinding()] param([Parameter(ValueFromPipeline)]$Rule)
    process { [pscustomobject]@{ InstanceID = $Rule.Name; Protocol = 'UDP'; DynamicTarget = 'Any';
        LocalPort = $(if ($Rule.Name -eq 'block') { '53' } else { 'Any' }); RemotePort = 'Any' } }
}
function Get-NetFirewallAddressFilter {
    [CmdletBinding()] param([Parameter(ValueFromPipeline)]$Rule)
    process { [pscustomobject]@{ InstanceID = $Rule.Name; LocalAddress = 'Any'; RemoteAddress = 'Any' } }
}
function Get-NetFirewallInterfaceFilter {
    [CmdletBinding()] param([Parameter(ValueFromPipeline)]$Rule)
    process { [pscustomobject]@{ InstanceID = $Rule.Name; InterfaceAlias = 'Any' } }
}
function Get-NetFirewallInterfaceTypeFilter {
    [CmdletBinding()] param([Parameter(ValueFromPipeline)]$Rule)
    process { [pscustomobject]@{ InstanceID = $Rule.Name; InterfaceType = 'Any' } }
}
function Get-NetFirewallSecurityFilter {
    [CmdletBinding()] param([Parameter(ValueFromPipeline)]$Rule)
    process { [pscustomobject]@{ InstanceID = $Rule.Name; LocalUser = 'Any'; RemoteUser = 'Any'; RemoteMachine = 'Any';
        Authentication = 'NotRequired'; Encryption = 'NotRequired'; OverrideBlockRules = $false } }
}
`
