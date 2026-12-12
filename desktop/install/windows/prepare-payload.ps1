param(
    [Parameter(Mandatory)][string]$Directory,
    [string]$SigningThumbprint = $env:WINDSHARE_SIGNING_THUMBPRINT
)
$ErrorActionPreference = 'Stop'
$SigningThumbprint = if ($null -eq $SigningThumbprint) { '' } else { $SigningThumbprint.Trim() }
$Directory = (Resolve-Path -LiteralPath $Directory).Path
$metadata = Get-Content -LiteralPath (Join-Path $Directory 'identity/identity.json') -Raw | ConvertFrom-Json
if (-not ($metadata.PSObject.Properties['registrationMode']) -or ($metadata.registrationMode -notin @('classic', 'sparse-msix'))) {
    throw "Invalid or missing registrationMode in identity.json: $($metadata.registrationMode)"
}
$registrationMode = [string]$metadata.registrationMode
$requiredPayloadBinaries = @('windshare-probe.exe', 'windshare.exe', 'windshare_desktop.dll', 'windshare_host.dll', 'windshare_shell.dll')
foreach ($binary in $requiredPayloadBinaries) {
    if (-not (Test-Path -LiteralPath (Join-Path $Directory $binary) -PathType Leaf)) {
        throw "Required Windows payload binary is missing: $binary"
    }
}
$archCandidates = if ([Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq [Runtime.InteropServices.Architecture]::Arm64) {
    @('arm64', 'x64')
} else {
    @('x64')
}
$sdkBases = @()
if ($env:WindowsSdkDir) {
    $sdkBases += (Join-Path $env:WindowsSdkDir 'bin')
}
if (${env:ProgramFiles(x86)}) {
    $sdkBases += (Join-Path ${env:ProgramFiles(x86)} 'Windows Kits/10/bin')
}
$tools = $null
foreach ($sdkBase in $sdkBases) {
    if (-not (Test-Path -LiteralPath $sdkBase -PathType Container)) { continue }
    $versions = Get-ChildItem -LiteralPath $sdkBase -Directory |
        Where-Object { $_.Name -match '^10\.0\.\d+\.0$' } |
        Sort-Object { [version]$_.Name } -Descending
    foreach ($sdk in $versions) {
        foreach ($arch in $archCandidates) {
            $candidateDir = Join-Path $sdk.FullName $arch
            if (Test-Path -LiteralPath (Join-Path $candidateDir 'mt.exe') -PathType Leaf) {
                $tools = $candidateDir
                break
            }
        }
        if ($tools) { break }
    }
    if ($tools) { break }
}
if (!$tools) { throw 'Windows SDK packaging tools (mt.exe) are required' }
function Invoke-Sdk([string]$Tool, [string[]]$Arguments) {
    & (Join-Path $tools $Tool) @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$Tool failed with exit code $LASTEXITCODE" }
}
function Invoke-PayloadSigning([string]$Thumbprint, [string]$ExpectedPublisher = '') {
    Import-Module (Join-Path $PSHOME 'Modules/Microsoft.PowerShell.Security/Microsoft.PowerShell.Security.psd1')
    $certificate = Get-Item -LiteralPath "Cert:\CurrentUser\My\$Thumbprint"
    if ($ExpectedPublisher -and ($certificate.Subject -ne $ExpectedPublisher)) {
        throw 'Signing certificate does not match the package publisher'
    }
    foreach ($binary in $requiredPayloadBinaries) {
        Invoke-Sdk 'signtool.exe' @('sign', '/fd', 'SHA256', '/sha1', $Thumbprint, '/s', 'My', (Join-Path $Directory $binary))
    }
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
if ($registrationMode -eq 'classic') {
    $signed = $false
    if ($SigningThumbprint) {
        # Authenticode-sign PE binaries after mt.exe embeds windshare.manifest so resource edits never invalidate signatures.
        Invoke-PayloadSigning -Thumbprint $SigningThumbprint
        $signed = $true
    }
    Write-Output "event=windows_payload_prepared mode=classic signed=$($signed.ToString().ToLowerInvariant()) channel=$($metadata.channel)"
    return
}
if (-not ($metadata.PSObject.Properties['sparsePackageMode']) -or ($metadata.sparsePackageMode -notin @('signed-msix', 'development-manifest'))) {
    throw "Invalid or missing sparsePackageMode in identity.json: $($metadata.sparsePackageMode)"
}
$sparsePackageMode = [string]$metadata.sparsePackageMode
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
if ($sparsePackageMode -eq 'development-manifest') {
    if ($metadata.channel -ne 'development') {
        throw 'Development manifest packaging is only allowed for the development channel'
    }
    if ($SigningThumbprint) {
        throw 'Unsigned development sparse-msix packaging does not accept WINDSHARE_SIGNING_THUMBPRINT'
    }
    # Loose-manifest Developer Mode registration (Add-AppxPackage -Register AppxManifest.xml)
    # neither consumes identity.msix nor trusts ephemeral self-signed signatures.
    Write-Output "event=windows_payload_prepared mode=sparse-msix sparse_mode=development-manifest signed=false channel=$($metadata.channel)"
    return
}
if (!$SigningThumbprint) {
    throw 'Signed sparse-msix packaging requires WINDSHARE_SIGNING_THUMBPRINT'
}
if ([string]::IsNullOrWhiteSpace([string]$metadata.publisher)) {
    throw 'Signed sparse-msix packaging requires publisher in identity.json'
}
Invoke-PayloadSigning -Thumbprint $SigningThumbprint -ExpectedPublisher ([string]$metadata.publisher)
$msixStage = Join-Path $Directory ("msix-stage-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $msixStage -Force | Out-Null
try {
    Copy-Item -LiteralPath (Join-Path $identityDirectory 'AppxManifest.xml') -Destination (Join-Path $msixStage 'AppxManifest.xml')
    # External binaries and build manifests are intentionally absent from the identity package.
    Invoke-Sdk 'makeappx.exe' @('pack', '/o', '/nv', '/d', $msixStage, '/p', (Join-Path $Directory 'identity.msix'))
} finally {
    if (Test-Path -LiteralPath $msixStage) { Remove-Item -LiteralPath $msixStage -Recurse -Force }
}
Invoke-Sdk 'signtool.exe' @('sign', '/fd', 'SHA256', '/sha1', $SigningThumbprint, '/s', 'My', (Join-Path $Directory 'identity.msix'))
Write-Output "event=windows_payload_prepared mode=sparse-msix sparse_mode=signed-msix signed=true channel=$($metadata.channel)"
