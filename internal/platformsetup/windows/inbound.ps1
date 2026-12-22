# Inspect the resultant policy by program. A local rule name identifies what we
# may edit, but says nothing about other rules that already govern this path.
function Get-ExecutableInboundRule([string]$Path) {
    $queryErrors = @()
    $applications = @(Get-NetFirewallApplicationFilter -PolicyStore ActiveStore -Program ([WildcardPattern]::Escape($Path)) -ErrorAction SilentlyContinue -ErrorVariable queryErrors)
    foreach ($failure in $queryErrors) {
        if ($failure.FullyQualifiedErrorId -notlike 'CmdletizationQuery_NotFound*') { throw $failure }
    }
    foreach ($app in $applications) {
        if ($app.Program -ine $Path -or ($app.Package -and $app.Package -ne 'Any')) { continue }
        # These associations are one-to-one. Incomplete evidence must never
        # turn a constrained rule into permission to add an unrestricted one.
        $rules = @($app | Get-NetFirewallRule -PolicyStore ActiveStore -ErrorAction Stop)
        if ($rules.Count -ne 1) { throw 'Expected one rule per application filter.' }
        $rule = $rules[0]
        if ($rule.Direction -ne 'Inbound' -or $rule.Enabled -ne 'True') { continue }
        if ($rule.PSObject.Properties['PackageFamilyName'] -and $rule.PackageFamilyName) { continue }
        $services = @($rule | Get-NetFirewallServiceFilter -ErrorAction Stop)
        if ($services.Count -ne 1 -or !$services[0].Service) { throw 'Missing or ambiguous service filter.' }
        if ($services[0].Service -ne 'Any') { continue }
        $ports = @($rule | Get-NetFirewallPortFilter -ErrorAction Stop)
        if ($ports.Count -ne 1 -or ![string]$ports[0].Protocol) { throw 'Missing or ambiguous protocol filter.' }
        $protocol = switch ([string]$ports[0].Protocol) {
            'UDP' { 'UDP' }; '17' { 'UDP' }
            'TCP' { 'TCP' }; '6' { 'TCP' }
            'Any' { 'Any' }; '256' { 'Any' }
        }
        if ($protocol) {
            [pscustomobject]@{ Rule = $rule; Port = $ports[0]; Protocol = $protocol }
        }
    }
}
