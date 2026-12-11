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
    Get-AppxPackage -Name $metadata.name | Remove-AppxPackage
    Write-Output "event=windows_identity_unregistered name=$($metadata.name)"
    return
}
$osBuild = [Environment]::OSVersion.Version.Build
if ($osBuild -lt 22000) {
    throw "Sparse Package registration requires Windows 11 (build 22000+, current build $osBuild)"
}
if ($DevelopmentRegistration -and $metadata.channel -ne 'development') {
    throw 'Development registration cannot be used for a release package'
}
if ($metadata.PSObject.Properties['sparsePackageMode'] -and $metadata.sparsePackageMode) {
    if ($DevelopmentRegistration -and $metadata.sparsePackageMode -ne 'development-manifest') {
        throw "Development registration cannot be used for sparsePackageMode=$($metadata.sparsePackageMode)"
    }
    if ((-not $DevelopmentRegistration) -and $metadata.sparsePackageMode -ne 'signed-msix') {
        throw "Signed MSIX registration cannot be used for sparsePackageMode=$($metadata.sparsePackageMode)"
    }
}
if ($DevelopmentRegistration) {
    Add-AppxPackage -Register (Join-Path $InstallDir 'identity\AppxManifest.xml') -ExternalLocation $InstallDir -ForceUpdateFromAnyVersion
} else {
    Add-AppxPackage -Path (Join-Path $InstallDir 'identity.msix') -ExternalLocation $InstallDir -ForceUpdateFromAnyVersion
}
$check = Start-Process -FilePath (Join-Path $InstallDir 'windshare.exe') -ArgumentList '--identity-check' -WindowStyle Hidden -PassThru -Wait
if ($check.ExitCode -ne 0) {
    throw 'Installed package identity check failed'
}
Write-Output "event=windows_identity_registered name=$($metadata.name) version=$($metadata.version)"
