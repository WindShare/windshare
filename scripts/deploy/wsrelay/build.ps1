[CmdletBinding()]
param(
    [switch]$RunTests,
    [string]$Release = ''
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$repositoryRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))
$artifactDirectory = Join-Path $repositoryRoot 'dist/deploy/wsrelay'
$artifactPath = Join-Path $artifactDirectory 'wsrelay-linux-amd64'
$manifestPath = Join-Path $artifactDirectory 'manifest.json'
$operationID = '{0}-{1}' -f (Get-Date).ToUniversalTime().ToString('yyyyMMddTHHmmssZ'), $PID
$imageTag = 'windshare-relay-build:' + [Guid]::NewGuid().ToString('N')
$containerID = ''
$imageCreated = $false
$binaryCandidate = ''
$manifestCandidate = ''
$originalLocation = Get-Location

$releaseTagPattern = '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
$maxReleaseLength = 64

function Invoke-NativeCommand([string]$FilePath, [string[]]$Arguments) {
    & $FilePath @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$FilePath exited with code $LASTEXITCODE" }
}

function Test-CanonicalReleaseTag([string]$Tag) {
    if ($Tag.Length -gt $maxReleaseLength -or $Tag -cnotmatch $releaseTagPattern) {
        return $false
    }
    foreach ($part in $Tag.Substring(1).Split('.')) {
        [uint64]$parsed = 0
        if (-not [uint64]::TryParse($part, [ref]$parsed)) {
            return $false
        }
    }
    return $true
}

try {
    $resolvedRelease = $Release.Trim()
    if (-not [string]::IsNullOrEmpty($resolvedRelease) -and -not (Test-CanonicalReleaseTag $resolvedRelease)) {
        throw "Invalid release '$resolvedRelease': must have the form vX.Y.Z without leading zeroes."
    }
    Set-Location $repositoryRoot
    if ($RunTests) {
        Invoke-NativeCommand 'make' @('rust')
    }
    # Docker owns the Linux/musl toolchain, so a Windows deployment build cannot
    # accidentally publish a PE executable or depend on the host's C linker.
    $revision = (Invoke-NativeCommand 'git' @('rev-parse', 'HEAD')).Trim()
    $sourceStatus = @(Invoke-NativeCommand 'git' @(
        'status', '--porcelain=v1', '--untracked-files=all', '--',
        'relay-rust', 'deploy/wsrelay/Dockerfile', 'scripts/deploy/wsrelay/build.ps1'
    ))
    $sourceDirty = $sourceStatus.Count -ne 0
    if ([string]::IsNullOrEmpty($resolvedRelease) -and -not $sourceDirty) {
        # Match GitHub Release stamping automatically when building from an exact clean release tag.
        $releaseTags = @(Invoke-NativeCommand 'git' @('tag', '--points-at', 'HEAD') |
            ForEach-Object { $_.Trim() } |
            Where-Object { Test-CanonicalReleaseTag $_ })
        if ($releaseTags.Count -eq 1) {
            $resolvedRelease = $releaseTags[0]
        }
    }
    if (-not [string]::IsNullOrEmpty($resolvedRelease) -and $sourceDirty) {
        throw "Cannot stamp release '$resolvedRelease' from a dirty build tree."
    }
    [IO.Directory]::CreateDirectory($artifactDirectory) | Out-Null
    $candidateSuffix = [Guid]::NewGuid().ToString('N')
    $binaryCandidate = "$artifactPath.$candidateSuffix.tmp"
    $manifestCandidate = "$manifestPath.$candidateSuffix.tmp"
    Write-Output "wsrelay_build operation_id=$operationID milestone=build_started revision=$revision release=$resolvedRelease"
    Invoke-NativeCommand 'docker' @(
        'build', '--platform', 'linux/amd64', '-f', 'deploy/wsrelay/Dockerfile',
        '--build-arg', "WINDSHARE_BUILD_RELEASE=$resolvedRelease",
        '--build-arg', "WINDSHARE_BUILD_COMMIT=$revision",
        '--build-arg', "WINDSHARE_BUILD_DIRTY=$($sourceDirty.ToString().ToLowerInvariant())",
        '-t', $imageTag, '.'
    )
    $imageCreated = $true
    $expectedVersion = if (-not [string]::IsNullOrEmpty($resolvedRelease)) {
        "wsrelay $resolvedRelease ($revision)"
    } elseif ($sourceDirty) {
        "wsrelay $revision-dirty"
    } else {
        "wsrelay $revision"
    }
    $actualVersion = (@(Invoke-NativeCommand 'docker' @(
        'run', '--rm', '--platform', 'linux/amd64', $imageTag, '--version'
    )) -join "`n").Trim()
    if ($actualVersion -cne $expectedVersion) {
        throw "Built relay version '$actualVersion' does not match expected '$expectedVersion'."
    }
    $containerID = (Invoke-NativeCommand 'docker' @('create', $imageTag)).Trim()
    Invoke-NativeCommand 'docker' @('cp', "${containerID}:/wsrelay", $binaryCandidate)
    $digest = (Get-FileHash -LiteralPath $binaryCandidate -Algorithm SHA256).Hash.ToLowerInvariant()
    $manifest = [ordered]@{
        schema_version = 2
        operation_id = $operationID
        created_at_utc = (Get-Date).ToUniversalTime().ToString('o')
        artifact = [IO.Path]::GetFileName($artifactPath)
        sha256 = $digest
        release = if ([string]::IsNullOrEmpty($resolvedRelease)) { $null } else { $resolvedRelease }
        revision = $revision
        target = 'linux/amd64'
        implementation = 'rust-native'
        source_dirty = $sourceDirty
        source_status = @($sourceStatus)
    }
    [IO.File]::WriteAllText($manifestCandidate, ($manifest | ConvertTo-Json -Depth 4) + [Environment]::NewLine)
    [IO.File]::Move($binaryCandidate, $artifactPath, $true)
    $binaryCandidate = ''
    [IO.File]::Move($manifestCandidate, $manifestPath, $true)
    $manifestCandidate = ''
    Write-Output "wsrelay_build operation_id=$operationID milestone=complete revision=$revision release=$resolvedRelease sha256=$digest"
    Write-Output "artifact=$artifactPath"
    Write-Output "manifest=$manifestPath"
} finally {
    if ($containerID) { & docker rm $containerID | Out-Null }
    if ($imageCreated) { & docker image rm $imageTag | Out-Null }
    foreach ($candidate in @($binaryCandidate, $manifestCandidate)) {
        if ($candidate -and [IO.File]::Exists($candidate)) { [IO.File]::Delete($candidate) }
    }
    Set-Location $originalLocation
}
