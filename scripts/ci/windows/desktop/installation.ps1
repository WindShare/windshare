function Get-DesktopScope([ValidateSet('development', 'release')][string]$Channel) {
    $isRelease = $Channel -ceq 'release'
    $expectedClsid = if ($isRelease) { '{C4C39339-1ADE-4A87-AE3F-20DB91EAC9A1}' } else { '{E09C97A5-7670-4317-877F-D14DBF33C9AB}' }
    $expectedVerbKey = if ($isRelease) { 'WindShare.Share' } else { 'WindShare.Share.Development' }
    $expectedAppId = if ($isRelease) { '{4B8359A6-9125-42F7-B7C5-8E77492E8C0B}' } else { '{9A4C1F58-53D4-4A6D-94B0-2D6B8E5B31C2}' }
    $expectedDescription = if ($isRelease) { 'WindShare' } else { 'WindShare (Development)' }

    $packageName = if ($isRelease) { 'WindShare.Desktop' } else { 'WindShare.Desktop.Development' }
    $packages = 'HKCU:\Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppModel\Repository\Packages'
    $clsidKey = "HKCU:\Software\Classes\CLSID\$expectedClsid"
    $defaultFolder = if ($isRelease) { 'WindShare Desktop' } else { 'WindShare Desktop Dev' }
    [pscustomobject]@{
        Channel = $Channel
        AppId = $expectedAppId
        Description = $expectedDescription
        PackageName = $packageName
        PackageKeyPattern = "$packages\${packageName}_*"
        ShortcutKey = "HKCU:\Software\$packageName.Shortcuts"
        Clsid = $expectedClsid
        ClsidKey = $clsidKey
        InprocKey = "$clsidKey\InprocServer32"
        VerbKey = "HKCU:\Software\Classes\AllFilesystemObjects\shell\$expectedVerbKey"
        LegacyVerbKeys = @("HKCU:\Software\Classes\*\shell\$expectedVerbKey", "HKCU:\Software\Classes\Directory\shell\$expectedVerbKey")
        UninstallKey = "HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\$($expectedAppId)_is1"
        StartShortcut = Join-Path ([Environment]::GetFolderPath('Programs')) "$expectedDescription.lnk"
        DesktopShortcut = Join-Path ([Environment]::GetFolderPath('DesktopDirectory')) "$expectedDescription.lnk"
        StatePath = Join-Path $env:LOCALAPPDATA "windshare\desktop\$Channel\supershare"
        DefaultDir = Join-Path $env:LOCALAPPDATA "Programs\$defaultFolder"
    }
}

function Get-ActivePayload([string]$InstallDir) {
    $generation = [IO.File]::ReadAllText((Join-Path $InstallDir 'windshare-active'))
    if ($generation -cnotmatch '^\d+\.\d+\.\d+\.\d+-\d+-(classic|manifest|msix|none)$') {
        throw "Invalid active generation: $generation"
    }
    Join-Path $InstallDir "versions\$generation"
}

function Get-DesktopRegistrationPaths($Scope) {
    @(
        $Scope.UninstallKey, $Scope.ClsidKey, $Scope.VerbKey, $Scope.StartShortcut,
        $Scope.DesktopShortcut, $Scope.ShortcutKey
    ) + $Scope.LegacyVerbKeys
}

function Assert-DesktopScopeClean($Scope) {
    # /DIR only isolates binaries. Reserve a clean profile so a regression cannot touch real activation data.
    $paths = (Get-DesktopRegistrationPaths $Scope) + @($Scope.StatePath, $Scope.DefaultDir)
    foreach ($path in $paths) {
        if (Test-Path -LiteralPath $path) {
            throw "Expected a clean $($Scope.Channel) installation scope, found $path"
        }
    }
    if (Test-Path -Path $Scope.PackageKeyPattern) {
        throw "Expected a clean profile without $($Scope.PackageName)"
    }
}

function Wait-Until([scriptblock]$Condition, [datetime]$Deadline, [string]$Label) {
    while ((Get-Date) -lt $Deadline) {
        if (& $Condition) { return }
        Start-Sleep -Milliseconds 250
    }
    throw "Timed out waiting for: $Label"
}

function Wait-DesktopUninstalled($Scope, [string]$InstallDir, [string]$RegistrationMode) {
    # Inno's uninstall key can disappear before its temporary copy retires the
    # uninstaller. Neither personal activation data nor a mapped DLL is a leak.
    $deadline = (Get-Date).AddSeconds(30)
    $paths = @(
        foreach ($file in 'unins000.exe', 'unins000.dat', 'unins000.msg', 'windshare.exe', 'windshare-active') {
            Join-Path $InstallDir $file
        }
    ) + (Get-DesktopRegistrationPaths $Scope) + $Scope.DefaultDir
    foreach ($path in $paths) {
        Wait-Until { -not (Test-Path -LiteralPath $path) } $deadline "removal of $path"
    }
    if ($RegistrationMode -ceq 'sparse-msix') {
        Wait-Until {
            -not (Get-AppxPackage -Name $Scope.PackageName -ErrorAction Stop)
        } $deadline "package removal ($($Scope.PackageName))"
    } elseif (Test-Path -Path $Scope.PackageKeyPattern) {
        throw "Classic unexpectedly registered $($Scope.PackageName)"
    }
    Write-Output "event=desktop_smoke_uninstalled channel=$($Scope.Channel) mode=$RegistrationMode"
}

function Invoke-DesktopUninstall($Scope, [string]$InstallDir, [string]$RegistrationMode) {
    $file = Join-Path $InstallDir 'unins000.exe'
    $log = Join-Path ([IO.Path]::GetTempPath()) ("windshare-uninstall-$($Scope.Channel)-" + [Guid]::NewGuid().ToString('N') + '.log')
    $options = @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/LOG=`"$log`"")
    try {
        $setup = Start-Process -FilePath $file -ArgumentList $options -WindowStyle Hidden -Wait -PassThru
        if ($setup.ExitCode -ne 0) { throw "$($Scope.Channel) uninstall failed with exit code $($setup.ExitCode)" }
        Wait-DesktopUninstalled $Scope $InstallDir $RegistrationMode
    } catch {
        if (Test-Path -LiteralPath $log -PathType Leaf) {
            try {
                Write-Output "event=desktop_uninstall_log_dump channel=$($Scope.Channel)"
                Get-Content -LiteralPath $log | Where-Object { $_ -match '\bevent=desktop_|error|failed|exception' } |
                    Select-Object -Last 40 | ForEach-Object { Write-Output $_ }
            } catch {
                Write-Warning "Failed to read uninstall log ${log}: $_"
            }
        }
        throw
    } finally {
        Remove-Item -LiteralPath $log -Force -ErrorAction SilentlyContinue
    }
}

function Undo-DesktopSmokeInstall($Scope, [string]$InstallDir, [string]$RegistrationMode) {
    try {
        # A failed postcondition must not start a second copy of a retiring uninstaller.
        if ((Test-Path -LiteralPath $Scope.UninstallKey) -and
            (Test-Path -LiteralPath (Join-Path $InstallDir 'unins000.exe') -PathType Leaf)) {
            Invoke-DesktopUninstall $Scope $InstallDir $RegistrationMode
        }
    } catch {
        Write-Warning "Smoke uninstall cleanup failed for $($Scope.Channel): $_"
    }
}

function Remove-DesktopSmokeRoot([string]$Root) {
    # Keep the original smoke failure visible if a process still holds a temporary file.
    try { Remove-Item -LiteralPath $Root -Recurse -Force -ErrorAction Stop }
    catch { Write-Warning "Smoke directory cleanup failed for ${Root}: $_" }
}

function New-ShellFixtures([string]$Root) {
    $fixtureDir = Join-Path $Root 'shell-fixtures'
    New-Item -ItemType Directory -Path $fixtureDir -Force | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $fixtureDir 'sample-folder') -Force | Out-Null
    1..16 | ForEach-Object {
        Set-Content -LiteralPath (Join-Path $fixtureDir ("sample-{0:D2}.txt" -f $_)) -Value "fixture $_" -Encoding ascii
    }
    return $fixtureDir
}

function Test-ComAndShellContextMenu($Scope, [string]$ExpectedIconPath, [string]$FixtureDir) {
    # Explorer DLLs must be unloaded before the next installation step.
    $pwshPath = (Get-Process -Id $PID).Path
    & $pwshPath -NoLogo -NoProfile -NonInteractive -STA -File "$PSScriptRoot/probe-shell.ps1" `
        -Channel $Scope.Channel -ExpectedIcon $ExpectedIconPath -ExpectedClsid $Scope.Clsid -FixtureDir $FixtureDir
    if ($LASTEXITCODE -ne 0) {
        throw "COM and Windows Shell context menu probe failed with exit code $LASTEXITCODE"
    }
}

function Assert-DesktopShortcuts($Scope, [string]$InstallDir, [string]$RegistrationMode) {
    $expected = $Scope.PackageName
    if ($RegistrationMode -ceq 'sparse-msix') {
        $package = Get-AppxPackage -Name $Scope.PackageName -ErrorAction Stop
        $expected = "$($package.PackageFamilyName)!WindShare"
    }
    # Exercise the production probe without inducing a real registration failure.
    $noPackage = 15700
    $expectedExit = if ($RegistrationMode -ceq 'sparse-msix') { 0 } else { $noPackage }
    $probe = Join-Path (Get-ActivePayload $InstallDir) 'windshare-probe.exe'
    $check = Start-Process -FilePath $probe -ArgumentList @('--shortcut-identity', $expected) `
        -WorkingDirectory $InstallDir -WindowStyle Hidden -Wait -PassThru
    if ($check.ExitCode -ne $expectedExit) {
        throw "Launcher identity check for '$expected' exited with $($check.ExitCode), expected $expectedExit"
    }
    $launcher = Join-Path $InstallDir 'windshare.exe'
    $shell = $null
    $links = $null
    try {
        $shell = New-Object -ComObject Shell.Application
        $links = New-Object -ComObject WScript.Shell
        foreach ($path in $Scope.StartShortcut, $Scope.DesktopShortcut) {
            if ($path -eq $Scope.DesktopShortcut -and -not (Test-Path -LiteralPath $path)) { continue }
            $folder = $null
            $item = $null
            $link = $null
            try {
                $folder = $shell.NameSpace((Split-Path -Parent $path))
                $item = $folder.ParseName((Split-Path -Leaf $path))
                $actual = $item.ExtendedProperty('System.AppUserModel.ID')
                $link = $links.CreateShortcut($path)
                if ($actual -cne $expected -or $link.TargetPath -ine $launcher -or $link.Arguments) {
                    throw "Unexpected shortcut $path (ID '$actual', target '$($link.TargetPath)', arguments '$($link.Arguments)')"
                }
            } finally {
                foreach ($com in @($link, $item, $folder)) {
                    if ($null -ne $com) { [void][Runtime.InteropServices.Marshal]::FinalReleaseComObject($com) }
                }
            }
        }
    } finally {
        foreach ($com in @($links, $shell)) {
            if ($null -ne $com) { [void][Runtime.InteropServices.Marshal]::FinalReleaseComObject($com) }
        }
    }
}

function Assert-DesktopHost([string]$InstallDir) {
    Write-Output 'event=desktop_smoke_host_check_start'
    $exe = Join-Path $InstallDir 'windshare.exe'
    $runtime = Join-Path (Get-ActivePayload $InstallDir) 'windshare_desktop.dll'
    $start = [Diagnostics.ProcessStartInfo]::new($exe, '--host-check')
    $start.WorkingDirectory = $InstallDir
    $start.UseShellExecute = $false
    $start.CreateNoWindow = $true
    $start.RedirectStandardOutput = $true
    $start.StandardOutputEncoding = [Text.Encoding]::UTF8
    $check = [Diagnostics.Process]::Start($start)
    try {
        $output = $check.StandardOutput.ReadToEndAsync()
        if (-not $check.WaitForExit(60000)) {
            $check.Kill($true)
            throw 'Installed host check timed out'
        }
        if ($check.ExitCode -ne 0) { throw "Installed host check failed with exit code $($check.ExitCode)" }
        $identity = $output.GetAwaiter().GetResult() | ConvertFrom-Json
        if ($identity.pid -ne $check.Id -or $identity.executable -ine $exe -or $identity.runtime -ine $runtime) {
            throw "The installed process did not run the selected host in place: $identity"
        }
        Write-Output "event=desktop_smoke_host_verified pid=$($check.Id) executable=$exe runtime=$runtime"
    } finally {
        $check.Dispose()
    }
}

function Test-ShellCandidate($Scope, [string]$Payload, [string]$Root) {
    # A working command is already registered. Only the DLL beside the copied
    # probe may satisfy the check, even when the working directory is healthy.
    $candidate = New-Item -ItemType Directory -Path (Join-Path $Root 'candidate')
    $probe = Join-Path $candidate.FullName 'windshare-probe.exe'
    $dll = Join-Path $candidate.FullName 'windshare_shell.dll'
    Copy-Item -LiteralPath (Join-Path $Payload 'windshare-probe.exe') -Destination $probe
    Copy-Item -LiteralPath (Join-Path $Payload 'windshare_shell.dll') -Destination $dll
    $clsid = ([guid]$Scope.Clsid).ToString()
    $check = {
        param([string]$Class)
        (Start-Process -FilePath $probe -ArgumentList '--shell-check', $Class -WorkingDirectory $Payload `
            -WindowStyle Hidden -Wait -PassThru).ExitCode
    }
    if ((& $check $clsid) -ne 0) { throw 'The staged Explorer command could not be created' }
    if ((& $check ([guid]::NewGuid().ToString())) -eq 0) { throw 'The probe accepted a different CLSID' }
    Set-Content -LiteralPath $dll -Value 'damaged' -Encoding ascii
    if ((& $check $clsid) -eq 0) { throw 'The probe accepted an unloadable Explorer DLL' }
}

function Assert-ClassicIntegration($Scope, [string]$Payload, [string]$FixtureDir) {
    $inproc = Get-ItemProperty -LiteralPath $Scope.InprocKey
    $expectedDll = Join-Path $Payload 'windshare_shell.dll'
    if ($inproc.'(default)' -ine $expectedDll) {
        throw "CLSID InprocServer32 = '$($inproc.'(default)')', expected '$expectedDll'"
    }
    if ($inproc.ThreadingModel -cne 'Apartment') {
        throw "CLSID ThreadingModel = '$($inproc.ThreadingModel)', expected 'Apartment'"
    }
    $verb = Get-ItemProperty -LiteralPath $Scope.VerbKey
    if ($verb.ExplorerCommandHandler -ine $Scope.Clsid) {
        throw "$($Scope.VerbKey) ExplorerCommandHandler = '$($verb.ExplorerCommandHandler)', expected '$($Scope.Clsid)'"
    }
    if ($verb.MultiSelectModel -cne 'Player') {
        throw "$($Scope.VerbKey) MultiSelectModel = '$($verb.MultiSelectModel)', expected 'Player'"
    }
    foreach ($legacyKey in $Scope.LegacyVerbKeys) {
        if (Test-Path -LiteralPath $legacyKey) {
            throw "Unexpected legacy split shell verb key present: $legacyKey"
        }
    }
    Test-ComAndShellContextMenu `
        -ExpectedIconPath (Join-Path $Payload 'windshare.ico') `
        -Scope $Scope `
        -FixtureDir $FixtureDir
}

function Test-ClassicUpgradeRollback($Scope, [string]$Installer, [string]$InstallDir, [string]$FixtureDir) {
    $previous = Get-ActivePayload $InstallDir
    $generation = Split-Path -Leaf $previous
    $log = Join-Path (Split-Path -Parent $InstallDir) 'rollback.log'
    Write-Output "event=desktop_smoke_rollback_start channel=$($Scope.Channel) generation=$generation"

    # This retry uses the same installer. Keep the identical launcher and
    # original provider until a successful publication allows the opt-out.
    $selector = [IO.File]::Open((Join-Path $InstallDir 'windshare-active'), 'Open', 'Read', 'Read')
    try {
        $options = @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', '/MERGETASKS=!contextmenu,desktopicon', "/LOG=`"$log`"")
        $setup = Start-Process -FilePath $Installer -ArgumentList $options -WindowStyle Hidden -Wait -PassThru
    } finally {
        $selector.Dispose()
    }
    # An early refusal would also leave a working installation without exercising rollback.
    $activationFailed = 20
    $failure = Select-String -LiteralPath $log -Pattern '\bevent=desktop_failed\b' | Select-Object -Last 1
    if ($setup.ExitCode -ne $activationFailed -or -not $failure -or
        $failure.Line -notmatch '\breason=selector_replace_failed\b' -or $failure.Line -notmatch '\brecovery=unchanged\b') {
        throw "Expected selector failure with unchanged launcher for $generation, got exit $($setup.ExitCode) $failure"
    }
    if ((Get-ActivePayload $InstallDir) -ine $previous -or (Test-Path -LiteralPath (Join-Path $InstallDir 'windshare-pending'))) {
        throw "Failed publication did not restore $generation"
    }
    if ((Test-Path -LiteralPath $Scope.DesktopShortcut) -or -not (Test-Path -LiteralPath $Scope.StartShortcut)) {
        throw 'Failed publication changed the installed shortcuts'
    }
    Assert-DesktopHost $InstallDir
    Assert-ClassicIntegration $Scope $previous $FixtureDir
    Write-Output "event=desktop_smoke_rollback_passed channel=$($Scope.Channel) generation=$generation"
}
