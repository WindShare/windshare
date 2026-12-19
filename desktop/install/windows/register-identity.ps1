param([Parameter(Mandatory)][string]$InstallDir)
$ErrorActionPreference = 'Stop'
$InstallDir = (Resolve-Path -LiteralPath $InstallDir).ProviderPath
$metadata = Get-Content -LiteralPath (Join-Path $InstallDir 'identity\identity.json') -Raw | ConvertFrom-Json
$expectedName = switch -CaseSensitive ($metadata.channel) {
    'development' { 'WindShare.Desktop.Development' }
    'release' { 'WindShare.Desktop' }
    default { throw 'Unknown Windows installation channel' }
}
if ($metadata.name -cne $expectedName) { throw 'Windows identity does not match the installation channel' }

$package = @{ ExternalLocation = $InstallDir; ForceUpdateFromAnyVersion = $true }
switch -CaseSensitive ($metadata.payloadKind) {
    'manifest' {
        if ($metadata.channel -ne 'development') { throw 'A release package requires signing' }
        $package.Register = $true
        $package.Path = Join-Path $InstallDir 'identity\AppxManifest.xml'
    }
    'msix' { $package.Path = Join-Path $InstallDir 'identity.msix' }
    default { throw 'Unknown Windows sparse payload kind' }
}

try {
    Add-AppxPackage @package
} catch {
    # Windows can refuse a different external root even for an identical package.
    # Keep the old registration for all other failures. Setup owns rollback if the retry fails.
    $differentLocation = '80073D0B'
    if ($_.Exception.HResult.ToString('X8') -ne $differentLocation -and
        $_.Exception.Message -notmatch "0x$differentLocation") { throw }
    Write-Output "event=windows_identity_relocating name=$expectedName version=$($metadata.version)"
    Get-AppxPackage -Name $expectedName | Remove-AppxPackage
    Add-AppxPackage @package
}

$check = Start-Process -FilePath (Join-Path $InstallDir 'windshare-probe.exe') -ArgumentList '--identity-check' -WindowStyle Hidden -PassThru -Wait
if ($check.ExitCode -ne 0) { throw 'Installed package identity check failed' }
Write-Output "event=windows_identity_registered name=$expectedName version=$($metadata.version)"
