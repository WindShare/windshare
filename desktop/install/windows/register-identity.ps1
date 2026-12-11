param(
    [Parameter(Mandatory)][string]$InstallDir,
    [switch]$DevelopmentRegistration,
    [switch]$Uninstall
)
$ErrorActionPreference = 'Stop'
$InstallDir = (Resolve-Path -LiteralPath $InstallDir).Path
$metadataPath = Join-Path $InstallDir 'identity\identity.json'
if (-not (Test-Path -LiteralPath $metadataPath -PathType Leaf)) {
    if ($Uninstall) { return }
    throw "Missing identity metadata at $metadataPath"
}
$metadata = Get-Content -LiteralPath $metadataPath -Raw | ConvertFrom-Json
if ($Uninstall) {
    Get-AppxPackage -Name $metadata.name -ErrorAction SilentlyContinue | Remove-AppxPackage
    return
}
if ($DevelopmentRegistration -and $metadata.channel -ne 'development') {
    throw 'Development registration cannot be used for a release package'
}
if ($DevelopmentRegistration) {
    Add-AppxPackage -Register (Join-Path $InstallDir 'identity\AppxManifest.xml') -ExternalLocation $InstallDir
} else {
    Add-AppxPackage -Path (Join-Path $InstallDir 'identity.msix') -ExternalLocation $InstallDir
}
$check = Start-Process -FilePath (Join-Path $InstallDir 'windshare.exe') -ArgumentList '--identity-check' -WindowStyle Hidden -PassThru -Wait
if ($check.ExitCode -ne 0) {
    throw 'Installed package identity check failed'
}
