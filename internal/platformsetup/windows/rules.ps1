Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$ownedGroup = 'WindShare installation'
$resultCode = 0
$changed = $false
$detail = ''
try {
    if ($RuleAction -notin 'add-missing', 'restore', 'remove') { throw 'Unknown firewall operation.' }
    $path = [IO.Path]::GetFullPath($Executable)
    $hasher = [Security.Cryptography.SHA256]::Create()
    try { $digest = $hasher.ComputeHash([Text.Encoding]::UTF8.GetBytes($path.ToLowerInvariant())) }
    finally { $hasher.Dispose() }
    $identity = ([BitConverter]::ToString($digest)).Replace('-', '').Substring(0, 16).ToLowerInvariant()
    $plans = @('UDP', 'TCP') | ForEach-Object {
        @{ Name = "WindShare-$identity-$_"; DisplayName = "WindShare direct connections ($_)";
            Group = $ownedGroup; Program = $path; Direction = 'Inbound'; Action = 'Allow';
            Protocol = $_; Profile = 'Any'; Enabled = 'True'; PolicyStore = 'PersistentStore' }
    }
    # A missing name is expected on first install. Treat every other query
    # failure as inconclusive before changing either protocol.
    $queryErrors = @()
    $existing = @(Get-NetFirewallRule -PolicyStore PersistentStore -Name $plans.Name -ErrorAction SilentlyContinue -ErrorVariable queryErrors)
    foreach ($failure in $queryErrors) {
        if ($failure.FullyQualifiedErrorId -notlike 'CmdletizationQuery_NotFound*') { throw $failure }
    }
    # Validate both owners before changing either rule. Similar display names are
    # not authority to edit another application's or an administrator's policy.
    foreach ($plan in $plans) {
        foreach ($rule in @($existing | Where-Object { $_.Name -ieq $plan.Name })) {
            $application = @($rule | Get-NetFirewallApplicationFilter -ErrorAction Stop)
            if ($rule.Group -cne $ownedGroup -or $application.Count -ne 1 -or $application[0].Program -ine $path) {
                $resultCode = 10
                throw 'Firewall rule ownership conflict.'
            }
        }
    }
    foreach ($plan in $plans) {
        $owned = @($existing | Where-Object { $_.Name -ieq $plan.Name })
        # Desktop preserves local edits. Explicit repair recreates the definition
        # because updating a rule in place can retain stale port and address filters.
        if ($owned.Count -gt 0) {
            if ($RuleAction -eq 'add-missing') { continue }
            $owned | Remove-NetFirewallRule -ErrorAction Stop
            $changed = $true
        }
        if ($RuleAction -ne 'remove') {
            New-NetFirewallRule @plan -ErrorAction Stop | Out-Null
            $changed = $true
        }
    }
} catch {
    if ($resultCode -eq 0) {
        $resultCode = if ($_.Exception -is [UnauthorizedAccessException]) { 5 } else { 1 }
    }
    $detail = $_.Exception.Message
}
$result = @{ Code = $resultCode; Changed = $changed; Detail = $detail } | ConvertTo-Json -Compress
# The elevated writer reports through a parent-owned pipe, never a privileged
# write to a caller-controlled file path. Preferences stay in the ordinary process.
if (Test-Path variable:ResultPipe) {
    $resultConnectTimeoutMilliseconds = 5000
    $pipe = [IO.Pipes.NamedPipeClientStream]::new('.', $ResultPipe, [IO.Pipes.PipeDirection]::Out)
    try {
        $pipe.Connect($resultConnectTimeoutMilliseconds)
        $writer = [IO.StreamWriter]::new($pipe, [Text.UTF8Encoding]::new($false))
        try { $writer.WriteLine($result); $writer.Flush() } finally { $writer.Dispose() }
    } finally { $pipe.Dispose() }
} else { $result }
exit $resultCode
