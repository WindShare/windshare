param(
    [Parameter(Mandatory)][string]$DevelopmentInstaller,
    [Parameter(Mandatory)][string]$ReleaseInstaller
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/installation.ps1"

function Invoke-ChannelSetup($App, [ValidateSet('install', 'repair', 'uninstall')][string]$Operation) {
    $options = @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART')
    $file = $App.Installer
    switch ($Operation) {
        'install' { $options += "/DIR=`"$($App.Root)`"" }
        'repair' { $options += '/MERGETASKS=desktopicon' }
        'uninstall' { $file = Join-Path $App.Root 'unins000.exe' }
    }
    Write-Output "event=desktop_channel_setup channel=$($App.Scope.Channel) operation=$Operation"
    $setup = Start-Process -FilePath $file -ArgumentList $options -WindowStyle Hidden -Wait -PassThru
    if ($setup.ExitCode -ne 0) {
        throw "$($App.Scope.Channel) $Operation failed with exit code $($setup.ExitCode)"
    }
    if ($Operation -eq 'uninstall') {
        Wait-Until { -not (Test-Path -LiteralPath $App.Scope.UninstallKey) } 30 'uninstall registry cleanup'
        Assert-DesktopScopeClean $App.Scope
    }
}

function Assert-ChannelInstalled($App, [string]$FixtureDir) {
    $scope = $App.Scope
    $location = Get-ItemPropertyValue -LiteralPath $scope.UninstallKey -Name InstallLocation
    $handler = Get-ItemPropertyValue -LiteralPath $scope.VerbKey -Name ExplorerCommandHandler
    $payload = Get-ActivePayload $App.Root
    $dll = (Get-Item -LiteralPath $scope.InprocKey).GetValue('')
    if ($location.TrimEnd('\') -ine $App.Root -or $handler -ine $scope.Clsid -or
        $dll -ine (Join-Path $payload 'windshare_shell.dll') -or
        -not (Test-Path -LiteralPath $scope.StartShortcut)) {
        throw "Wrong installation or Explorer registration for $($scope.Channel)"
    }
    Assert-DesktopShortcuts $scope $App.Root 'classic'
    $icon = Join-Path $payload 'windshare.ico'
    Test-ComAndShellContextMenu -Scope $scope -ExpectedIconPath $icon -FixtureDir $FixtureDir
}

function Test-ChannelIsolation($Resident, $Other, [string]$FixtureDir) {
    Invoke-ChannelSetup $Resident install
    # A mapped desktop executable should only block setup for its own channel.
    $exe = Join-Path (Get-ActivePayload $Resident.Root) 'windshare.exe'
    $lock = [IO.File]::Open($exe, 'Open', 'Read', 'Read')
    try {
        Invoke-ChannelSetup $Other install
        Assert-ChannelInstalled $Resident $FixtureDir
        Assert-ChannelInstalled $Other $FixtureDir

        # Setup must find its own existing location and apply the option only there.
        Invoke-ChannelSetup $Other repair
        if (-not (Test-Path -LiteralPath $Other.Scope.DesktopShortcut) -or
            (Test-Path -LiteralPath $Resident.Scope.DesktopShortcut)) {
            throw 'Desktop shortcut preference crossed channels'
        }
        Assert-ChannelInstalled $Resident $FixtureDir
        Assert-ChannelInstalled $Other $FixtureDir

        Invoke-ChannelSetup $Other uninstall
        Assert-ChannelInstalled $Resident $FixtureDir
    } finally {
        $lock.Dispose()
    }
    Invoke-ChannelSetup $Resident uninstall
}

$development = @{
    Scope = Get-DesktopScope development
    Installer = (Resolve-Path -LiteralPath $DevelopmentInstaller).Path
}
$release = @{
    Scope = Get-DesktopScope release
    Installer = (Resolve-Path -LiteralPath $ReleaseInstaller).Path
}
Assert-DesktopScopeClean $development.Scope
Assert-DesktopScopeClean $release.Scope
$root = [IO.Directory]::CreateTempSubdirectory('windshare-channels-').FullName
$development.Root = Join-Path $root 'Desktop Dev'
$release.Root = Join-Path $root 'Desktop Release'
try {
    $fixtures = New-ShellFixtures $root
    Test-ChannelIsolation $release $development $fixtures
    Test-ChannelIsolation $development $release $fixtures
    Write-Output 'event=desktop_channel_isolation_passed'
} finally {
    foreach ($app in $development, $release) {
        if (Test-Path -LiteralPath (Join-Path $app.Root 'unins000.exe')) {
            try { Invoke-ChannelSetup $app uninstall }
            catch { Write-Warning "Smoke cleanup failed: $_" }
        }
    }
    Remove-Item -LiteralPath $root -Recurse -Force
}
