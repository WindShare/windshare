param(
    [Parameter(Mandatory)][string]$Directory,
    [Parameter(Mandatory)][string]$SdkBin,
    [string]$SigningThumbprint
)
$ErrorActionPreference = 'Stop'
$Directory = (Resolve-Path -LiteralPath $Directory).Path
$metadata = Get-Content -LiteralPath (Join-Path $Directory 'identity/identity.json') -Raw | ConvertFrom-Json
$kind = $metadata.payloadKind
if ($kind -cnotin @('classic', 'manifest', 'msix')) { throw "Invalid Windows payload kind: $kind" }
function Invoke-Sdk([string]$Tool, [string[]]$Arguments) {
    & (Join-Path $SdkBin $Tool) @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$Tool failed with exit code $LASTEXITCODE" }
}
# Preserve GPUI's Common Controls, OS compatibility and heap declarations. The
# packaging manifest augments the executable's runtime manifest; replacing it prevents Windows loading it.
$baseline = Join-Path $Directory 'runtime.manifest'
try {
    Invoke-Sdk 'mt.exe' @('-nologo', "-inputresource:$(Join-Path $Directory 'windshare.exe');#1", "-out:$baseline")
    Invoke-Sdk 'mt.exe' @('-nologo', '-manifest', $baseline, (Join-Path $Directory 'identity/windshare.manifest'), "-outputresource:$(Join-Path $Directory 'windshare.exe');#1")
} finally {
    if (Test-Path -LiteralPath $baseline) { Remove-Item -LiteralPath $baseline }
}
if ($kind -ceq 'classic') { return }
# Sparse packages resolve visual resources from the external content root, not the
# identity manifest directory. The index must live beside the executable and Assets.
$identityDirectory = Join-Path $Directory 'identity'
$resourceConfig = Join-Path $Directory 'priconfig.xml'
$resourceFiles = Join-Path $Directory 'resources.resfiles'
try {
    Invoke-Sdk 'makepri.exe' @('createconfig', '/cf', $resourceConfig, '/dq', 'en-US', '/pv', '10.0.0', '/o')
    $resourceConfiguration = [xml](Get-Content -LiteralPath $resourceConfig -Raw)
    # Explicit relative paths preserve the manifest's Assets namespace and exclude
    # binaries or old indexes. All themes and sizes belong in one runtime index.
    [void]$resourceConfiguration.resources.RemoveChild($resourceConfiguration.resources.packaging)
    $resourceConfiguration.resources.index.startIndexAt = 'resources.resfiles'
    $fileIndexer = $resourceConfiguration.CreateElement('indexer-config')
    $fileIndexer.SetAttribute('type', 'resfiles')
    $fileIndexer.SetAttribute('qualifierDelimiter', '.')
    [void]$resourceConfiguration.resources.index.AppendChild($fileIndexer)
    $resourceConfiguration.Save($resourceConfig)
    Get-ChildItem -LiteralPath (Join-Path $Directory 'Assets') -Filter '*.png' -File |
        Sort-Object Name | ForEach-Object { 'Assets\' + $_.Name } |
        Set-Content -LiteralPath $resourceFiles -Encoding utf8
    Invoke-Sdk 'makepri.exe' @('new', '/pr', $Directory, '/mn', (Join-Path $identityDirectory 'AppxManifest.xml'), '/cf', $resourceConfig, '/of', (Join-Path $Directory 'resources.pri'), '/o')
} finally {
    # Keep MakePRI's input as the exact asset receipt for this generation, even across mode changes.
    if (Test-Path -LiteralPath $resourceConfig) { Remove-Item -LiteralPath $resourceConfig }
}
if ($kind -ceq 'manifest') {
    if ($metadata.channel -ne 'development') {
        throw 'Development manifest packaging is only allowed for the development channel'
    }
    if ($SigningThumbprint) {
        throw 'Unsigned development sparse-msix packaging does not accept WINDSHARE_SIGNING_THUMBPRINT'
    }
    # Loose-manifest Developer Mode registration (Add-AppxPackage -Register AppxManifest.xml)
    # neither consumes identity.msix nor trusts ephemeral self-signed signatures.
    return
}
if (!$SigningThumbprint) {
    throw 'Signed sparse-msix packaging requires WINDSHARE_SIGNING_THUMBPRINT'
}
if ([string]::IsNullOrWhiteSpace([string]$metadata.publisher)) {
    throw 'Signed sparse-msix packaging requires publisher in identity.json'
}
Import-Module (Join-Path $PSHOME 'Modules/Microsoft.PowerShell.Security/Microsoft.PowerShell.Security.psd1')
$certificate = Get-Item -LiteralPath "Cert:\CurrentUser\My\$SigningThumbprint"
# Even -cne can equate distinct Unicode sequences that hash to different publisher IDs.
if (-not [string]::Equals($certificate.Subject, [string]$metadata.publisher, [StringComparison]::Ordinal)) {
    throw 'WINDSHARE_PACKAGE_PUBLISHER must exactly match the signing certificate Subject, including case and whitespace.'
}
$msixStage = Join-Path $Directory ("msix-stage-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $msixStage -Force | Out-Null
try {
    Copy-Item -LiteralPath (Join-Path $identityDirectory 'AppxManifest.xml') -Destination (Join-Path $msixStage 'AppxManifest.xml')
    # External binaries and build manifests are intentionally absent from the identity package.
    Invoke-Sdk 'makeappx.exe' @('pack', '/o', '/nv', '/d', $msixStage, '/p', (Join-Path $Directory 'identity.msix'))
} finally {
    if (Test-Path -LiteralPath $msixStage) { Remove-Item -LiteralPath $msixStage -Recurse -Force }
}
