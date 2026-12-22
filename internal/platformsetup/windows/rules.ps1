Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$ownedGroup = 'WindShare installation'
$fileNotFound = 2
$operationTimeout = 1460
$resultCode = 0
$changed = $false
$preservedBlock = $false
$owned = @{}
$detail = ''
try {
    if ($RuleAction -notin 'inspect', 'add-missing', 'restore', 'remove') { throw 'Unknown firewall operation.' }
    $path = [IO.Path]::GetFullPath($Executable)
    # .NET Framework skips expanding an 8.3 parent when the leaf is absent.
    if (-not [IO.File]::Exists($path) -and $path.Contains('~')) {
        $tail = @()
        $dir = $path
        while ($dir -and -not [IO.Directory]::Exists($dir)) {
            $parent = [IO.Path]::GetDirectoryName($dir)
            if (-not $parent -or $parent -eq $dir) { break }
            $tail = @([IO.Path]::GetFileName($dir)) + $tail
            $dir = $parent
        }
        if ($dir -and [IO.Directory]::Exists($dir) -and $tail.Count -gt 0) {
            $path = [IO.Path]::GetFullPath($dir)
            foreach ($part in $tail) { $path = [IO.Path]::Combine($path, $part) }
        }
    }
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
    foreach ($rule in $existing) {
        if ($rule.Name -notin $plans.Name) { continue }
        $application = @($rule | Get-NetFirewallApplicationFilter -ErrorAction Stop)
        if ($rule.Group -cne $ownedGroup -or $application.Count -ne 1 -or $application[0].Program -ine $path) {
            $resultCode = 10
            throw 'Firewall rule ownership conflict.'
        }
        $owned.Add($rule.Name, $rule)
    }
    # Repeat this same ownership check after consent, before removing anything.
    if ($RuleAction -eq 'inspect') { return ($owned.Count -gt 0) }
    # Even a narrow allow or block is a deliberate policy for its protocol.
    # Finish all reads before writing so a failed lookup cannot widen access.
    $coveredProtocols = @{}
    if ($RuleAction -eq 'add-missing' -and $owned.Count -lt $plans.Count) {
        foreach ($entry in (Get-ExecutableInboundRule $path)) {
            $coveredProtocols[$entry.Protocol] = $true
            # A block may be limited to a profile or port. Report its presence
            # without inferring whether a particular connection will fail.
            if ([string]$entry.Rule.Action -eq 'Block') { $preservedBlock = $true }
        }
    }
    foreach ($plan in $plans) {
        $rule = $owned[$plan.Name]
        if ($RuleAction -eq 'add-missing') {
            if ($rule -or $coveredProtocols['Any'] -or $coveredProtocols[$plan.Protocol]) { continue }
            if (-not [IO.File]::Exists($path)) {
                $resultCode = $fileNotFound
                throw 'The target executable is no longer available.'
            }
        } elseif ($RuleAction -eq 'remove' -and -not $rule) { continue }
        # A slow lookup or the previous protocol may outlive the caller. Keep
        # explicit repair's remove/recreate pair together once it has started.
        if ((Test-Path variable:WriterDeadline) -and [DateTime]::UtcNow -ge $WriterDeadline) {
            $resultCode = $operationTimeout
            throw 'The firewall rule operation expired.'
        }
        if ($rule) {
            $rule | Remove-NetFirewallRule -ErrorAction Stop
            $changed = $true
        }
        if ($RuleAction -ne 'remove') {
            New-NetFirewallRule @plan -ErrorAction Stop | Out-Null
            $changed = $true
        }
    }
} catch {
    if ($RuleAction -eq 'inspect') { throw }
    if ($resultCode -eq 0) {
        $resultCode = if ($_.Exception -is [UnauthorizedAccessException]) { 5 } else { 1 }
    }
    $detail = $_.Exception.Message
}
$result = @{
    Code = $resultCode; Changed = $changed; OwnedBefore = $owned.Count
    PreservedBlock = $preservedBlock; Detail = $detail
} | ConvertTo-Json -Compress
# The elevated writer reports through a parent-owned pipe, never a privileged
# write to a caller-controlled file path. Preferences stay in the ordinary process.
if (Test-Path variable:ResultPipe) {
    # The parent starts listening before launch. Once expired, only try an
    # immediate delivery in case it is still waiting for the result.
    $resultConnectTimeoutMilliseconds = if ([DateTime]::UtcNow -ge $WriterDeadline) { 0 } else { 5000 }
    $pipe = [IO.Pipes.NamedPipeClientStream]::new('.', $ResultPipe, [IO.Pipes.PipeDirection]::Out)
    try {
        $pipe.Connect($resultConnectTimeoutMilliseconds)
        $writer = [IO.StreamWriter]::new($pipe, [Text.UTF8Encoding]::new($false))
        try { $writer.WriteLine($result); $writer.Flush() } finally { $writer.Dispose() }
    } finally { $pipe.Dispose() }
} else { $result }
exit $resultCode
