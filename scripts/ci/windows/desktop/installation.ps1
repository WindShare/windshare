function Get-DesktopScope([ValidateSet('development', 'release')][string]$Channel) {
    $isRelease = $Channel -ceq 'release'
    $expectedClsid = if ($isRelease) { '{C4C39339-1ADE-4A87-AE3F-20DB91EAC9A1}' } else { '{E09C97A5-7670-4317-877F-D14DBF33C9AB}' }
    $expectedVerbKey = if ($isRelease) { 'WindShare.Share' } else { 'WindShare.Share.Development' }
    $expectedAppId = if ($isRelease) { '{4B8359A6-9125-42F7-B7C5-8E77492E8C0B}' } else { '{9A4C1F58-53D4-4A6D-94B0-2D6B8E5B31C2}' }
    $expectedDescription = if ($isRelease) { 'WindShare' } else { 'WindShare (Development)' }

    $clsidKey = "HKCU:\Software\Classes\CLSID\$expectedClsid"
    $defaultFolder = if ($isRelease) { 'WindShare Desktop' } else { 'WindShare Desktop Dev' }
    [pscustomobject]@{
        Channel = $Channel
        AppId = $expectedAppId
        Description = $expectedDescription
        PackageName = if ($isRelease) { 'WindShare.Desktop' } else { 'WindShare.Desktop.Development' }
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

function Assert-DesktopScopeClean($Scope) {
    # /DIR only isolates binaries. Setup also owns registrations, shortcuts and activation state.
    $paths = @(
        $Scope.UninstallKey, $Scope.ClsidKey, $Scope.VerbKey, $Scope.StartShortcut,
        $Scope.DesktopShortcut, $Scope.StatePath, $Scope.DefaultDir
    ) + $Scope.LegacyVerbKeys
    foreach ($path in $paths) {
        if (Test-Path -LiteralPath $path) {
            throw "Expected a clean $($Scope.Channel) installation scope, found $path"
        }
    }
    $packages = 'HKCU:\Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppModel\Repository\Packages'
    if (Test-Path -Path "$packages\$($Scope.PackageName)_*") {
        throw "Expected a clean profile without $($Scope.PackageName)"
    }
}

function Wait-Until([scriptblock]$Condition, [int]$TimeoutSeconds, [string]$Label) {
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if (& $Condition) { return }
        Start-Sleep -Milliseconds 250
    }
    throw "Timed out waiting for: $Label"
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
