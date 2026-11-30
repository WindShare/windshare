[CmdletBinding()]
param(
    [string]$Destination = (Join-Path $env:LOCALAPPDATA 'Programs\WindShare'),
    [string]$StateDirectory = (Join-Path $env:LOCALAPPDATA 'WindShare'),
    [ValidateSet('Ask', 'Configure', 'Skip')][string]$Firewall = 'Ask',
    [switch]$Uninstall
)
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
Import-Module (Join-Path $PSScriptRoot 'network.psm1') -Force
$sourceRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))
$destinationRoot = [IO.Path]::GetFullPath($Destination)
$executable = Join-Path $destinationRoot 'wind.exe'

function Test-CanonicalReleaseTag([string]$Tag) {
    if ($Tag.Length -gt 64 -or $Tag -cnotmatch '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$') {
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

function Invoke-InstallerGit([string]$GitPath, [string[]]$Arguments) {
    $startInfo = [Diagnostics.ProcessStartInfo]::new()
    $startInfo.FileName = $GitPath
    $startInfo.UseShellExecute = $false
    $startInfo.CreateNoWindow = $true
    $startInfo.RedirectStandardOutput = $true
    $startInfo.RedirectStandardError = $true
    foreach ($argument in $Arguments) {
        $startInfo.ArgumentList.Add($argument)
    }
    foreach ($name in @($startInfo.Environment.Keys)) {
        if ($name.StartsWith('GIT_', [StringComparison]::OrdinalIgnoreCase)) {
            $null = $startInfo.Environment.Remove($name)
        }
    }
    $startInfo.Environment['GIT_TERMINAL_PROMPT'] = '0'
    $startInfo.Environment['LC_ALL'] = 'C'

    $process = [Diagnostics.Process]::new()
    $process.StartInfo = $startInfo
    try {
        if (-not $process.Start()) {
            return @{ ExitCode = -1; Output = '' }
        }
        $stdoutTask = $process.StandardOutput.ReadToEndAsync()
        $stderrTask = $process.StandardError.ReadToEndAsync()
        $process.WaitForExit()
        $stdout = $stdoutTask.GetAwaiter().GetResult()
        $null = $stderrTask.GetAwaiter().GetResult()
        return @{ ExitCode = $process.ExitCode; Output = $stdout }
    } catch {
        return @{ ExitCode = -1; Output = '' }
    } finally {
        $process.Dispose()
    }
}

function Resolve-WindBuildLDFlags([string]$Root) {
    $gitCommands = @(Get-Command git -CommandType Application -All -ErrorAction SilentlyContinue)
    if ($gitCommands.Count -eq 0) {
        return ''
    }
    $gitPath = [IO.Path]::GetFullPath([string]$gitCommands[0].Source)
    # Require the checkout root itself to be the Git toplevel so extracted source
    # bundles nested inside an unrelated Git repo never inherit outer history.
    $topResult = Invoke-InstallerGit -GitPath $gitPath -Arguments @('-C', $Root, 'rev-parse', '--show-toplevel')
    if ($topResult.ExitCode -ne 0) {
        return ''
    }
    $rawTop = $topResult.Output.Trim()
    if ([string]::IsNullOrEmpty($rawTop)) {
        return ''
    }
    $normalizedTop = [IO.Path]::GetFullPath($rawTop).TrimEnd('\', '/')
    $normalizedRoot = [IO.Path]::GetFullPath($Root).TrimEnd('\', '/')
    if (-not [string]::Equals($normalizedTop, $normalizedRoot, [StringComparison]::OrdinalIgnoreCase)) {
        return ''
    }

    $commitResult = Invoke-InstallerGit -GitPath $gitPath -Arguments @('-C', $Root, 'rev-parse', '--verify', 'HEAD')
    if ($commitResult.ExitCode -ne 0) {
        return ''
    }
    $commit = $commitResult.Output.Trim()
    if ($commit -cnotmatch '^[0-9a-f]{40}$') {
        return ''
    }

    $statusResult = Invoke-InstallerGit -GitPath $gitPath -Arguments @('-C', $Root, 'status', '--porcelain=v1', '--untracked-files=all')
    if ($statusResult.ExitCode -ne 0) {
        return ''
    }
    $dirty = 'false'
    $release = ''
    if (-not [string]::IsNullOrWhiteSpace($statusResult.Output)) {
        $dirty = 'true'
    } else {
        $tagsResult = Invoke-InstallerGit -GitPath $gitPath -Arguments @('-C', $Root, 'tag', '--points-at', 'HEAD')
        if ($tagsResult.ExitCode -eq 0 -and -not [string]::IsNullOrWhiteSpace($tagsResult.Output)) {
            $canonicalTags = @(
                $tagsResult.Output -split '\r?\n' |
                    ForEach-Object { $_.Trim() } |
                    Where-Object { -not [string]::IsNullOrEmpty($_) -and (Test-CanonicalReleaseTag $_) }
            )
            if ($canonicalTags.Count -eq 1) {
                $release = $canonicalTags[0]
            }
        }
    }

    $pkg = 'github.com/windshare/windshare/internal/buildinfo'
    if (-not [string]::IsNullOrEmpty($release)) {
        return "-X ${pkg}.release=$release -X ${pkg}.commit=$commit -X ${pkg}.dirty=false"
    }
    return "-X ${pkg}.commit=$commit -X ${pkg}.dirty=$dirty"
}

if ($Uninstall) {
    Invoke-WindShareNetworkSetup -Executable $executable -StateDirectory $StateDirectory -Choice Remove
    if (Test-Path -LiteralPath $executable) { Remove-Item -LiteralPath $executable -Force }
    return
}
[IO.Directory]::CreateDirectory($destinationRoot) | Out-Null
$binary = Join-Path $sourceRoot 'wind.exe'
# Source identity takes precedence over untracked executables left by local builds.
if (Test-Path -LiteralPath (Join-Path $sourceRoot 'go.mod')) {
    Push-Location $sourceRoot
    $previousWorkspace = $env:GOWORK
    try {
        $env:GOWORK = 'off'
        & go run ./scripts/ci/_piondeps
        if ($LASTEXITCODE -ne 0) { throw 'Pinned dependency verification failed.' }
        $buildArgs = @('build', '-trimpath', '-buildvcs=false')
        $ldflags = Resolve-WindBuildLDFlags -Root $sourceRoot
        if (-not [string]::IsNullOrEmpty($ldflags)) {
            $buildArgs += @('-ldflags', $ldflags)
        }
        $buildArgs += @('-o', $executable, './cmd/wind')
        & go @buildArgs
        if ($LASTEXITCODE -ne 0) { throw 'WindShare build failed.' }
    } finally { $env:GOWORK = $previousWorkspace; Pop-Location }
} elseif (Test-Path -LiteralPath $binary -PathType Leaf) {
    Copy-Item -LiteralPath $binary -Destination $executable -Force
} else {
    throw 'Expected a complete source checkout/source bundle or a release binary bundle.'
}
try { Invoke-WindShareNetworkSetup -Executable $executable -StateDirectory $StateDirectory -Choice $Firewall }
catch { Write-Warning "Optional network setup: $($_.Exception.Message) Run wind doctor network to inspect this executable's rules." }
Write-Output "Installed $executable. Add $destinationRoot to PATH if desired."
