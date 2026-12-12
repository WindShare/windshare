[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$AssetsDir,
    [string]$Version = '',
    [ValidateSet('release', 'development')][string]$Channel = 'release',
    [ValidateSet('classic', 'sparse-msix')][string]$RegistrationMode = 'classic',
    [ValidateSet('debug', 'release')][string]$Profile = 'release',
    [ValidateSet('amd64', 'arm64')][string]$Arch = 'amd64'
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
if (Test-Path Variable:PSNativeCommandUseErrorActionPreference) {
    $PSNativeCommandUseErrorActionPreference = $false
}

$expectedFileVersion = $null
if (-not [string]::IsNullOrWhiteSpace($Version)) {
    if ($Channel -cne 'release') {
        throw '-Version is only valid when -Channel is release'
    }
    if ($Profile -cne 'release') {
        throw '-Version requires -Profile release'
    }
    if ($Version -cmatch '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$') {
        $expectedFileVersion = "$($Matches[1]).$($Matches[2]).$($Matches[3]).0"
    } else {
        throw "Invalid release version: $Version"
    }
    $installerName = "windshare-desktop-$Version-windows-$Arch.exe"
} else {
    if ($Channel -ceq 'release') {
        throw 'Release smoke verification requires -Version'
    }
    $installerName = if ($RegistrationMode -ceq 'sparse-msix') {
        "windshare-desktop-windows-$Arch-$Profile-sparse-msix.exe"
    } else {
        "windshare-desktop-windows-$Arch-$Profile.exe"
    }
}

$checksumName = "SHA256SUMS-desktop-windows-$Arch"
$resolvedAssets = (Resolve-Path -LiteralPath $AssetsDir).Path
$installerPath = Join-Path $resolvedAssets $installerName
$checksumPath = Join-Path $resolvedAssets $checksumName

if (-not (Test-Path -LiteralPath $installerPath -PathType Leaf)) {
    throw "Missing Windows desktop installer: $installerPath"
}
if (-not (Test-Path -LiteralPath $checksumPath -PathType Leaf)) {
    throw "Missing Windows desktop checksum manifest: $checksumPath"
}

$checksumLines = @(Get-Content -LiteralPath $checksumPath | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
if ($checksumLines.Count -ne 1) {
    throw "Expected 1 checksum line in $checksumPath (got $($checksumLines.Count))"
}
if ($checksumLines[0] -cnotmatch '^([0-9a-f]{64})  (.+)$') {
    throw "Malformed checksum line in ${checksumPath}: $($checksumLines[0])"
}
$expectedHash = $Matches[1]
$checksumFile = $Matches[2]
if ($checksumFile -cne $installerName) {
    throw "Checksum manifest entry '$checksumFile' does not match '$installerName'"
}
$actualHash = (Get-FileHash -LiteralPath $installerPath -Algorithm SHA256).Hash.ToLowerInvariant()
if ($actualHash -cne $expectedHash) {
    throw "Installer SHA-256 mismatch: expected $expectedHash, got $actualHash"
}

. "$PSScriptRoot/desktop/installation.ps1"
$scope = Get-DesktopScope $Channel
Assert-DesktopScopeClean $scope

$pwshPath = [IO.Path]::GetFullPath((Get-Process -Id $PID).Path)

function Start-LockHelper([string]$Mode, [string]$TargetPath, [string]$ReadyFile) {
    $helperScript = @'
param([string]$Mode, [string]$TargetPath, [string]$ReadyFile)
$ErrorActionPreference = 'Stop'
if ($Mode -eq 'dll') {
    Add-Type -TypeDefinition @"
using System;
using System.Runtime.InteropServices;
public static class NativeDllLoader {
    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    public static extern IntPtr LoadLibraryW(string lpLibFileName);
    [DllImport("kernel32.dll", SetLastError = true)]
    public static extern bool FreeLibrary(IntPtr hModule);
}
"@
    $module = [NativeDllLoader]::LoadLibraryW($TargetPath)
    if ($module -eq [IntPtr]::Zero) {
        throw "LoadLibraryW failed for $TargetPath (err=$([Runtime.InteropServices.Marshal]::GetLastWin32Error()))"
    }
    Set-Content -LiteralPath $ReadyFile -Value 'ready' -Encoding ascii
    try {
        while ($true) { Start-Sleep -Milliseconds 200 }
    } finally {
        [void][NativeDllLoader]::FreeLibrary($module)
    }
} elseif ($Mode -eq 'file') {
    $stream = [IO.File]::Open($TargetPath, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::Read)
    Set-Content -LiteralPath $ReadyFile -Value 'ready' -Encoding ascii
    try {
        while ($true) { Start-Sleep -Milliseconds 200 }
    } finally {
        $stream.Dispose()
    }
} else {
    throw "Unknown lock mode: $Mode"
}
'@
    $scriptFile = Join-Path $env:TEMP ("windshare-lock-helper-" + [Guid]::NewGuid().ToString('N') + '.ps1')
    Set-Content -LiteralPath $scriptFile -Value $helperScript -Encoding utf8
    $proc = Start-Process -FilePath $pwshPath `
        -ArgumentList @('-NoLogo', '-NoProfile', '-NonInteractive', '-File', "`"$scriptFile`"", '-Mode', $Mode, '-TargetPath', "`"$TargetPath`"", '-ReadyFile', "`"$ReadyFile`"") `
        -PassThru -WindowStyle Hidden
    Wait-Until {
        if ($proc.HasExited) { throw "Lock helper ($Mode) exited prematurely with code $($proc.ExitCode)" }
        Test-Path -LiteralPath $ReadyFile -PathType Leaf
    } 15 "lock helper ready ($Mode)"
    return [pscustomobject]@{ Process = $proc; ScriptFile = $scriptFile; ReadyFile = $ReadyFile }
}

function Stop-LockHelper($Helper) {
    if ($null -eq $Helper) { return }
    try {
        if (-not $Helper.Process.HasExited) {
            Stop-Process -Id $Helper.Process.Id -Force -ErrorAction SilentlyContinue
            $Helper.Process.WaitForExit(5000) | Out-Null
        }
    } catch {}
    foreach ($f in @($Helper.ScriptFile, $Helper.ReadyFile)) {
        if ($f -and (Test-Path -LiteralPath $f)) {
            Remove-Item -LiteralPath $f -Force -ErrorAction SilentlyContinue
        }
    }
}

function Get-RawUserPath {
    # Leave HKCU untouched, including whether the value exists and its unexpanded spelling.
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment')
    if ($null -eq $key) { return $null }
    try {
        return $key.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    } finally {
        $key.Dispose()
    }
}

function Assert-CliUnchanged([string]$Step) {
    if ((Get-RawUserPath) -cne $originalUserPath) {
        throw "Desktop changed the user PATH during $Step"
    }
    if ((Get-FileHash -LiteralPath $cliExe -Algorithm SHA256).Hash -cne $originalCliHash) {
        throw "Desktop changed the standalone CLI during $Step"
    }
    if (Test-Path -LiteralPath (Join-Path $installDir 'wind.exe')) {
        throw "Unexpected bundled CLI during $Step"
    }
}

$smokeRoot = Join-Path ([IO.Path]::GetTempPath()) ('windshare-desktop-smoke-' + [Guid]::NewGuid().ToString('N'))
# Deliberately include a space in the install path to verify quoting across Inno Setup, COM, and scripts.
$installDir = Join-Path $smokeRoot 'WindShare App'
$cliDir = Join-Path $smokeRoot 'Standalone CLI'
$cliExe = Join-Path $cliDir 'wind.exe'
$originalUserPath = Get-RawUserPath
$fixtureDir = New-ShellFixtures $smokeRoot

$installed = $false
$dllLockHelper = $null
$exeLockHelper = $null
$cliLock = $null

try {
    New-Item -ItemType Directory -Path $cliDir, $installDir | Out-Null
    Set-Content -LiteralPath $cliExe -Value 'standalone-cli' -Encoding ascii
    # Even an apparent local receipt must not authorize takeover without installation records.
    [IO.File]::WriteAllText((Join-Path $cliDir 'desktop.id'), $scope.AppId.Trim('{}'))
    $originalCliHash = (Get-FileHash -LiteralPath $cliExe -Algorithm SHA256).Hash

    Write-Output 'event=desktop_smoke_foreign_directory_start'
    $foreignInstall = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$cliDir`"") `
        -WindowStyle Hidden -Wait -PassThru
    if ($foreignInstall.ExitCode -eq 0) {
        $installDir = $cliDir
        $installed = $true
        throw 'Installer accepted a non-empty standalone CLI directory'
    }
    if ((Test-Path -LiteralPath $scope.UninstallKey) -or @(Get-ChildItem -LiteralPath $cliDir -Force).Count -ne 2) {
        throw 'Rejected install left files or a registration behind'
    }
    Assert-CliUnchanged 'rejected install'

    # Hold the same sharing lock as a running command throughout the Desktop lifecycle.
    $cliLock = [IO.File]::Open($cliExe, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::Read)
    Write-Output "event=desktop_smoke_install_start installer=$installerName channel=$Channel dir=$installDir"
    $installProc = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$installDir`"") `
        -WindowStyle Hidden -Wait -PassThru
    if ($installProc.ExitCode -ne 0) {
        throw "Silent install failed with exit code $($installProc.ExitCode)"
    }
    $installed = $true
    Assert-CliUnchanged 'install'
    if ((Test-Path -LiteralPath $scope.DesktopShortcut) -or -not (Test-Path -LiteralPath $scope.StartShortcut)) {
        throw 'Unexpected default shortcut selection'
    }

    $payload = Get-ActivePayload $installDir
    foreach ($file in 'windshare.exe', 'windshare_host.dll', 'windshare_shell.dll', 'windshare.ico') {
        if (-not (Test-Path -LiteralPath (Join-Path $payload $file) -PathType Leaf)) {
            throw "Missing active file $file"
        }
    }
    $requiredFiles = @(
        'desktop.id',
        'windshare.exe',
        'LICENSE',
        'NOTICE',
        'THIRD_PARTY_LICENSES\pion-sctp-LICENSE',
        'THIRD_PARTY_LICENSES\manrope-OFL.txt',
        'README.txt',
        'unins000.exe'
    )
    foreach ($rel in $requiredFiles) {
        $full = Join-Path $installDir $rel
        if (-not (Test-Path -LiteralPath $full -PathType Leaf)) {
            throw "Missing installed file: $full"
        }
    }
    # windshare-app.ico is only a build-time SetupIconFile input; windshare.exe embeds its own PE icon.
    if (Test-Path -LiteralPath (Join-Path $installDir 'windshare-app.ico')) {
        throw "Unexpected build-time windshare-app.ico installed in $installDir"
    }

    $windshareExe = Join-Path $payload 'windshare.exe'
    $versionInfo = [Diagnostics.FileVersionInfo]::GetVersionInfo($windshareExe)
    if ($expectedFileVersion -and ($versionInfo.FileVersion -cne $expectedFileVersion)) {
        throw "windshare.exe FileVersion = '$($versionInfo.FileVersion)', expected '$expectedFileVersion'"
    }
    if ($versionInfo.ProductName -cne 'WindShare') {
        throw "windshare.exe ProductName = '$($versionInfo.ProductName)', expected 'WindShare'"
    }
    if ($versionInfo.FileDescription -cne $scope.Description) {
        throw "windshare.exe FileDescription = '$($versionInfo.FileDescription)', expected '$($scope.Description)'"
    }

    Write-Output 'event=desktop_smoke_host_check_start'
    $launcher = Join-Path $installDir 'windshare.exe'
    $hostCheck = Start-Process -FilePath $launcher -ArgumentList @('--host-check') -WorkingDirectory $installDir -Wait -PassThru -NoNewWindow
    if ($hostCheck.ExitCode -ne 0) {
        throw "Installed windshare.exe --host-check exited with code $($hostCheck.ExitCode)"
    }

    if ($RegistrationMode -ceq 'classic') {
        foreach ($forbidden in @('identity', 'Assets', 'resources.pri', 'identity.msix', 'register-identity.ps1')) {
            if (Test-Path -LiteralPath (Join-Path $payload $forbidden)) {
                throw "Unexpected non-classic artifact installed in classic mode: $forbidden"
            }
        }
        $inproc = Get-ItemProperty -LiteralPath $scope.InprocKey
        $expectedDll = Join-Path $payload 'windshare_shell.dll'
        if ($inproc.'(default)' -ine $expectedDll) {
            throw "CLSID InprocServer32 = '$($inproc.'(default)')', expected '$expectedDll'"
        }
        if ($inproc.ThreadingModel -cne 'Apartment') {
            throw "CLSID ThreadingModel = '$($inproc.ThreadingModel)', expected 'Apartment'"
        }
        $verb = Get-ItemProperty -LiteralPath $scope.VerbKey
        if ($verb.ExplorerCommandHandler -ine $scope.Clsid) {
            throw "$($scope.VerbKey) ExplorerCommandHandler = '$($verb.ExplorerCommandHandler)', expected '$($scope.Clsid)'"
        }
        if ($verb.MultiSelectModel -cne 'Player') {
            throw "$($scope.VerbKey) MultiSelectModel = '$($verb.MultiSelectModel)', expected 'Player'"
        }
        foreach ($legacyKey in $scope.LegacyVerbKeys) {
            if (Test-Path -LiteralPath $legacyKey) {
                throw "Unexpected legacy split shell verb key present: $legacyKey"
            }
        }
        Test-ComAndShellContextMenu `
            -ExpectedIconPath (Join-Path $payload 'windshare.ico') `
            -Scope $scope `
            -FixtureDir $fixtureDir
    } elseif ($RegistrationMode -ceq 'sparse-msix') {
        foreach ($msixFile in @('identity\identity.json', 'resources.pri', 'register-identity.ps1')) {
            if (-not (Test-Path -LiteralPath (Join-Path $payload $msixFile) -PathType Leaf)) {
                throw "Missing sparse-msix installed file: $msixFile"
            }
        }
        if (Test-Path -LiteralPath (Join-Path $payload 'identity\windshare.manifest')) {
            throw 'Unexpected build-time identity\windshare.manifest installed in sparse-msix mode'
        }
        $assetsDirInstalled = Join-Path $payload 'Assets'
        $assetPngs = @(Get-ChildItem -LiteralPath $assetsDirInstalled -Filter '*.png' -File -ErrorAction SilentlyContinue)
        if ($assetPngs.Count -eq 0) {
            throw "Missing visual PNG assets under $assetsDirInstalled"
        }
        $assetIcos = @(Get-ChildItem -LiteralPath $assetsDirInstalled -Filter '*.ico' -File -ErrorAction SilentlyContinue)
        if ($assetIcos.Count -gt 0) {
            throw "Unexpected duplicate .ico files under ${assetsDirInstalled}: $($assetIcos.Name -join ', ')"
        }
        $metadata = Get-Content -LiteralPath (Join-Path $payload 'identity\identity.json') -Raw | ConvertFrom-Json
        if ($metadata.channel -cne $Channel) {
            throw "Unexpected installed identity channel: $($metadata.channel) (expected $Channel)"
        }
        if ($metadata.registrationMode -cne 'sparse-msix') {
            throw "Unexpected installed registrationMode: $($metadata.registrationMode) (expected sparse-msix)"
        }
        if ($metadata.sparsePackageMode -ceq 'signed-msix') {
            if (-not (Test-Path -LiteralPath (Join-Path $payload 'identity.msix') -PathType Leaf)) {
                throw 'Missing identity.msix in signed-msix install'
            }
            if (Test-Path -LiteralPath (Join-Path $payload 'identity\AppxManifest.xml')) {
                throw 'Unexpected loose identity\AppxManifest.xml in signed-msix install'
            }
        } elseif ($metadata.sparsePackageMode -ceq 'development-manifest') {
            if (-not (Test-Path -LiteralPath (Join-Path $payload 'identity\AppxManifest.xml') -PathType Leaf)) {
                throw 'Missing identity\AppxManifest.xml in development-manifest install'
            }
            if (Test-Path -LiteralPath (Join-Path $payload 'identity.msix')) {
                throw 'Unexpected identity.msix in development-manifest install'
            }
        } else {
            throw "Unsupported installed sparsePackageMode: $($metadata.sparsePackageMode)"
        }
        $idCheck = Start-Process -FilePath $windshareExe -ArgumentList @('--identity-check') -WorkingDirectory $installDir -Wait -PassThru -NoNewWindow
        if ($idCheck.ExitCode -ne 0) {
            throw "Installed sparse-msix windshare.exe --identity-check exited with code $($idCheck.ExitCode)"
        }
    } else {
        throw "Unsupported registrationMode: $RegistrationMode"
    }

    # An installation record alone must not claim a directory whose ownership changed.
    $receipt = Join-Path $installDir 'desktop.id'
    $oldIdentity = [IO.File]::ReadAllText($receipt)
    try {
        [IO.File]::WriteAllText($receipt, 'unrelated')
        $stale = Start-Process -FilePath $installerPath `
            -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') `
            -WindowStyle Hidden -Wait -PassThru
        if ($stale.ExitCode -eq 0 -or [IO.File]::ReadAllText($receipt) -cne 'unrelated') {
            throw 'A stale installation record allowed takeover of an unrelated folder'
        }
    } finally {
        [IO.File]::WriteAllText($receipt, $oldIdentity)
    }
    # Repair must retain both the custom location and an explicit Explorer opt-out.
    $extraFile = Join-Path $installDir 'windshare_shell.dll.backup.old'
    [IO.File]::WriteAllText($extraFile, 'unrelated')
    if ($RegistrationMode -ceq 'classic') {
        Write-Output 'event=desktop_smoke_repair_start'
        foreach ($taskOptions in @('/MERGETASKS=!contextmenu', '')) {
            $repairArgs = @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART')
            if ($taskOptions) { $repairArgs += $taskOptions }
            $repair = Start-Process -FilePath $installerPath -ArgumentList $repairArgs -WindowStyle Hidden -Wait -PassThru
            if ($repair.ExitCode -ne 0 -or (Test-Path -LiteralPath $scope.VerbKey) -or (Test-Path -LiteralPath $scope.DefaultDir)) {
                throw "Repair failed to preserve custom location or Explorer opt-out (exit $($repair.ExitCode))"
            }
            Assert-CliUnchanged 'repair'
        }
    }

    # Only active Desktop files should block an upgrade or removal.
    $payload = Get-ActivePayload $installDir
    $windshareExe = Join-Path $payload 'windshare.exe'
    $hostDll = Join-Path $payload 'windshare_host.dll'
    foreach ($guardTarget in @(
        @{ Name = 'windshare.exe'; Path = $windshareExe; Ready = 'upgrade-exe-lock.ready' },
        @{ Name = 'windshare_host.dll'; Path = $hostDll; Ready = 'upgrade-host-lock.ready' }
    )) {
        Write-Output "event=desktop_smoke_running_app_upgrade_guard_start binary=$($guardTarget.Name)"
        $exeLockHelper = Start-LockHelper -Mode 'file' -TargetPath $guardTarget.Path -ReadyFile (Join-Path $smokeRoot $guardTarget.Ready)
        $blockedUpgrade = Start-Process -FilePath $installerPath `
            -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$installDir`"", '/TASKS=contextmenu') `
            -WindowStyle Hidden -Wait -PassThru
        if ($blockedUpgrade.ExitCode -eq 0) {
            throw "Silent upgrade unexpectedly succeeded while $($guardTarget.Name) was in use"
        }
        if ($exeLockHelper.Process.HasExited) {
            throw "Silent upgrade terminated process holding $($guardTarget.Name)"
        }
        Assert-CliUnchanged 'blocked upgrade'
        Stop-LockHelper $exeLockHelper
        $exeLockHelper = $null
    }

    # Explorer can still hold the shell extension when a user upgrades.
    Write-Output 'event=desktop_smoke_locked_dll_upgrade_start'
    $shellDll = Join-Path $payload 'windshare_shell.dll'
    $dllLockHelper = Start-LockHelper -Mode 'dll' -TargetPath $shellDll -ReadyFile (Join-Path $smokeRoot 'dll-lock-upgrade.ready')
    $upgradeProc = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', '/MERGETASKS=contextmenu') `
        -WindowStyle Hidden -Wait -PassThru
    if ($upgradeProc.ExitCode -ne 0) {
        throw "Silent upgrade while windshare_shell.dll was locked failed with exit code $($upgradeProc.ExitCode)"
    }
    Assert-CliUnchanged 'upgrade'
    if ($RegistrationMode -ceq 'classic' -and -not (Test-Path -LiteralPath $scope.VerbKey)) {
        throw 'Explorer opt-in was not applied during upgrade'
    }
    $replacement = Get-ActivePayload $installDir
    if ($replacement -eq $payload -or -not (Test-Path -LiteralPath $shellDll)) {
        throw 'Setup must publish a fresh generation without replacing the mapped extension'
    }
    $windshareExe = Join-Path $replacement 'windshare.exe'
    $hostDll = Join-Path $replacement 'windshare_host.dll'
    $shellDll = Join-Path $replacement 'windshare_shell.dll'
    if ($RegistrationMode -ceq 'classic' -and (Get-ItemProperty -LiteralPath $scope.InprocKey).'(default)' -ine $shellDll) {
        throw 'COM still points at a retired generation'
    }
    Stop-LockHelper $dllLockHelper
    $dllLockHelper = $null

    $uninstaller = Join-Path $installDir 'unins000.exe'
    foreach ($guardTarget in @(
        @{ Name = 'windshare.exe'; Path = $windshareExe; Ready = 'exe-lock.ready' },
        @{ Name = 'windshare_host.dll'; Path = $hostDll; Ready = 'host-lock.ready' }
    )) {
        Write-Output "event=desktop_smoke_running_app_uninstall_guard_start binary=$($guardTarget.Name)"
        $exeLockHelper = Start-LockHelper -Mode 'file' -TargetPath $guardTarget.Path -ReadyFile (Join-Path $smokeRoot $guardTarget.Ready)
        $blockedUninstall = Start-Process -FilePath $uninstaller `
            -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') `
            -WindowStyle Hidden -Wait -PassThru
        if ($blockedUninstall.ExitCode -eq 0) {
            throw "Silent uninstall unexpectedly succeeded while $($guardTarget.Name) was in use"
        }
        if (-not (Test-Path -LiteralPath $windshareExe -PathType Leaf)) {
            throw "Aborted uninstall deleted windshare.exe while $($guardTarget.Name) was in use"
        }
        if (-not (Test-Path -LiteralPath $scope.UninstallKey)) {
            throw "Aborted uninstall removed uninstall registry entry while $($guardTarget.Name) was in use"
        }
        Assert-CliUnchanged 'blocked uninstall'
        Stop-LockHelper $exeLockHelper
        $exeLockHelper = $null
    }

    # The uninstaller owns only the installed files, even when Explorer still maps the DLL.
    Write-Output 'event=desktop_smoke_locked_dll_uninstall_start'
    $dllLockHelper = Start-LockHelper -Mode 'dll' -TargetPath $shellDll -ReadyFile (Join-Path $smokeRoot 'dll-lock-uninstall.ready')
    $uninstallProc = Start-Process -FilePath $uninstaller `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') `
        -WindowStyle Hidden -Wait -PassThru
    if ($uninstallProc.ExitCode -ne 0) {
        throw "Silent uninstall while windshare_shell.dll was locked failed with exit code $($uninstallProc.ExitCode)"
    }
    $installed = $false

    # Inno Setup's uninstaller copies itself to %TEMP% and finishes cleanup asynchronously after exit.
    Wait-Until { -not (Test-Path -LiteralPath $windshareExe) } 30 'windshare.exe removal'
    Wait-Until { -not (Test-Path -LiteralPath $uninstaller) } 30 'uninstaller removal'
    if ((Test-Path -LiteralPath $payload) -or (Test-Path -LiteralPath (Join-Path $installDir 'windshare-active'))) {
        throw 'Uninstall left a retired generation or an active selection behind'
    }
    $unexpected = @(Get-ChildItem -LiteralPath $installDir -File -Recurse -Force | Where-Object {
        $_.FullName -notin @($extraFile, $shellDll, (Join-Path $replacement '.windshare'))
    })
    if ($unexpected) { throw "Unexpected leftovers after uninstall: $unexpected" }
    if ([IO.File]::ReadAllText($extraFile) -cne 'unrelated') { throw 'Uninstall modified user data' }
    if (@(Get-ChildItem -LiteralPath $smokeRoot -Filter "windshare-shell-stale.$($scope.AppId.Trim('{}')).*.old" -ErrorAction SilentlyContinue).Count -ne 0) {
        throw "Uninstall unexpectedly wrote stale shell DLL into install parent directory: $smokeRoot"
    }
    Wait-Until { -not (Test-Path -LiteralPath $scope.UninstallKey) } 30 'uninstall registry cleanup'
    Assert-CliUnchanged 'uninstall'
    if ($RegistrationMode -ceq 'classic') {
        foreach ($regKey in @($scope.ClsidKey, $scope.VerbKey)) {
            Wait-Until { -not (Test-Path -LiteralPath $regKey) } 15 "registry cleanup ($regKey)"
        }
    }
    Stop-LockHelper $dllLockHelper
    $dllLockHelper = $null

    Write-Output "event=desktop_smoke_passed channel=$Channel version=$Version arch=$Arch mode=$RegistrationMode"
} finally {
    if ($null -ne $cliLock) { $cliLock.Dispose() }
    Stop-LockHelper $exeLockHelper
    Stop-LockHelper $dllLockHelper
    if ($installed) {
        $uninstaller = Join-Path $installDir 'unins000.exe'
        if (Test-Path -LiteralPath $uninstaller -PathType Leaf) {
            try {
                Start-Process -FilePath $uninstaller -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') -WindowStyle Hidden -Wait | Out-Null
            } catch {
                Write-Warning "Best-effort smoke uninstall failed: $($_.Exception.Message)"
            }
        }
    }
    if (Test-Path -LiteralPath $smokeRoot) {
        Start-Sleep -Milliseconds 500
        Remove-Item -LiteralPath $smokeRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}
