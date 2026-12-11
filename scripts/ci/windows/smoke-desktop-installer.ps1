[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$AssetsDir,
    [Parameter(Mandatory)][string]$Version,
    [Parameter(Mandatory)][string]$CommitSHA,
    [ValidateSet('amd64', 'arm64')][string]$Arch = 'amd64'
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
if (Test-Path Variable:PSNativeCommandUseErrorActionPreference) {
    $PSNativeCommandUseErrorActionPreference = $false
}

if ($Version -cmatch '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$') {
    $expectedFileVersion = "$($Matches[1]).$($Matches[2]).$($Matches[3]).0"
} else {
    throw "Invalid release version: $Version"
}
if ($CommitSHA -cnotmatch '^[0-9a-f]{40}$') {
    throw "Invalid release commit SHA: $CommitSHA"
}

$installerName = "windshare-desktop-$Version-windows-$Arch.exe"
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

$releaseClsid = '{C4C39339-1ADE-4A87-AE3F-20DB91EAC9A1}'
$clsidKey = "HKCU:\Software\Classes\CLSID\$releaseClsid"
$inprocKey = "$clsidKey\InprocServer32"
$fileVerbKey = 'HKCU:\Software\Classes\*\shell\WindShare.Share'
$dirVerbKey = 'HKCU:\Software\Classes\Directory\shell\WindShare.Share'
$uninstallRegKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\{4B8359A6-9125-42F7-B7C5-8E77492E8C0B}_is1'

function Wait-Until([scriptblock]$Condition, [int]$TimeoutSeconds, [string]$Label) {
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if (& $Condition) { return }
        Start-Sleep -Milliseconds 250
    }
    throw "Timed out waiting for: $Label"
}

function Test-ComExplorerCommand([string]$ExpectedIconPath, [string]$ExpectedClsid) {
    # Probe COM activation in an isolated child process so Explorer/COM DLL locks
    # are guaranteed released before silent uninstallation runs.
    $probeScript = @'
param([string]$ExpectedIcon, [string]$ExpectedClsid)
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @"
using System;
using System.Runtime.InteropServices;

[ComImport, Guid("a08ce4d0-fa25-44ab-b57c-c7b1c323e0b9"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
public interface IExplorerCommandProbe {
    int GetTitle(IntPtr psiItemArray, [MarshalAs(UnmanagedType.LPWStr)] out string ppszName);
    int GetIcon(IntPtr psiItemArray, [MarshalAs(UnmanagedType.LPWStr)] out string ppszIcon);
    int GetToolTip(IntPtr psiItemArray, [MarshalAs(UnmanagedType.LPWStr)] out string ppszInfotip);
    int GetCanonicalName(out Guid pguidCommandName);
    int GetState(IntPtr psiItemArray, bool fOkToBeSlow, out uint pCmdState);
    int Invoke(IntPtr psiItemArray, IntPtr pbc);
    int GetFlags(out uint pFlags);
    int EnumSubCommands(out IntPtr ppEnum);
}

public static class WindShareComProbe {
    public static string[] Inspect(string clsidText) {
        Type comType = Type.GetTypeFromCLSID(new Guid(clsidText), true);
        object instance = Activator.CreateInstance(comType);
        try {
            var cmd = (IExplorerCommandProbe)instance;
            string title;
            int hrTitle = cmd.GetTitle(IntPtr.Zero, out title);
            if (hrTitle != 0) throw new COMException("GetTitle failed", hrTitle);
            string icon;
            int hrIcon = cmd.GetIcon(IntPtr.Zero, out icon);
            if (hrIcon != 0) throw new COMException("GetIcon failed", hrIcon);
            Guid canonical;
            int hrGuid = cmd.GetCanonicalName(out canonical);
            if (hrGuid != 0) throw new COMException("GetCanonicalName failed", hrGuid);
            return new[] { title, icon, canonical.ToString("B").ToUpperInvariant() };
        } finally {
            Marshal.FinalReleaseComObject(instance);
        }
    }
}
"@
$result = [WindShareComProbe]::Inspect($ExpectedClsid)
if ($result[0] -notin @('Share with WindShare', '用 WindShare 分享')) {
    throw "Unexpected Explorer command title: $($result[0])"
}
if ($result[1] -ine $ExpectedIcon) {
    throw "Unexpected Explorer command icon: $($result[1]) (expected $ExpectedIcon)"
}
if ($result[2] -cne $ExpectedClsid.ToUpperInvariant()) {
    throw "Unexpected Explorer command canonical CLSID: $($result[2])"
}
Write-Output "event=desktop_com_probe_passed title=$($result[0]) clsid=$($result[2])"
'@
    $probeFile = Join-Path $env:TEMP ("windshare-com-probe-" + [Guid]::NewGuid().ToString('N') + '.ps1')
    try {
        Set-Content -LiteralPath $probeFile -Value $probeScript -Encoding utf8
        $pwsh = [IO.Path]::GetFullPath((Get-Process -Id $PID).Path)
        & $pwsh -NoLogo -NoProfile -NonInteractive -File $probeFile -ExpectedIcon $ExpectedIconPath -ExpectedClsid $ExpectedClsid
        if ($LASTEXITCODE -ne 0) {
            throw "COM Explorer command probe failed with exit code $LASTEXITCODE"
        }
    } finally {
        if (Test-Path -LiteralPath $probeFile) {
            Remove-Item -LiteralPath $probeFile -Force
        }
    }
}

$smokeRoot = Join-Path ([IO.Path]::GetTempPath()) ('windshare-desktop-smoke-' + [Guid]::NewGuid().ToString('N'))
$installDir = Join-Path $smokeRoot 'app'
New-Item -ItemType Directory -Path $smokeRoot -Force | Out-Null

$installed = $false
try {
    Write-Output "event=desktop_smoke_install_start installer=$installerName dir=$installDir"
    $installProc = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=$installDir", '/TASKS=contextmenu') `
        -Wait -PassThru
    if ($installProc.ExitCode -ne 0) {
        throw "Silent install failed with exit code $($installProc.ExitCode)"
    }
    $installed = $true

    $requiredFiles = @(
        'windshare.exe',
        'windshare_host.dll',
        'windshare_shell.dll',
        'wind.exe',
        'windshare.ico',
        'windshare-app.ico',
        'LICENSE',
        'README.txt',
        'unins000.exe',
        'identity\identity.json'
    )
    foreach ($rel in $requiredFiles) {
        $full = Join-Path $installDir $rel
        if (-not (Test-Path -LiteralPath $full -PathType Leaf)) {
            throw "Missing installed file: $full"
        }
    }

    $windshareExe = Join-Path $installDir 'windshare.exe'
    $versionInfo = [Diagnostics.FileVersionInfo]::GetVersionInfo($windshareExe)
    if ($versionInfo.FileVersion -cne $expectedFileVersion) {
        throw "windshare.exe FileVersion = '$($versionInfo.FileVersion)', expected '$expectedFileVersion'"
    }
    if ($versionInfo.ProductName -cne 'WindShare') {
        throw "windshare.exe ProductName = '$($versionInfo.ProductName)', expected 'WindShare'"
    }

    Write-Output 'event=desktop_smoke_host_check_start'
    $hostCheck = Start-Process -FilePath $windshareExe -ArgumentList @('--host-check') -WorkingDirectory $installDir -Wait -PassThru -NoNewWindow
    if ($hostCheck.ExitCode -ne 0) {
        throw "Installed windshare.exe --host-check exited with code $($hostCheck.ExitCode)"
    }

    $windExe = Join-Path $installDir 'wind.exe'
    $windOut = Join-Path $smokeRoot 'wind-version.out'
    $windErr = Join-Path $smokeRoot 'wind-version.err'
    $windProc = Start-Process -FilePath $windExe -ArgumentList @('--version') -WorkingDirectory $installDir `
        -RedirectStandardOutput $windOut -RedirectStandardError $windErr -Wait -PassThru -NoNewWindow
    if ($windProc.ExitCode -ne 0) {
        throw "Installed wind.exe --version exited with code $($windProc.ExitCode)"
    }
    $errText = if (Test-Path -LiteralPath $windErr) { Get-Content -LiteralPath $windErr -Raw } else { '' }
    if (-not [string]::IsNullOrEmpty($errText)) {
        throw "Installed wind.exe --version wrote unexpected stderr: $errText"
    }
    $actualWindVersion = (Get-Content -LiteralPath $windOut -Raw).Trim()
    $expectedWindVersion = "wind $Version ($CommitSHA)"
    if ($actualWindVersion -cne $expectedWindVersion) {
        throw "Installed wind.exe --version = '$actualWindVersion', expected '$expectedWindVersion'"
    }

    $metadata = Get-Content -LiteralPath (Join-Path $installDir 'identity\identity.json') -Raw | ConvertFrom-Json
    if ($metadata.channel -cne 'release') {
        throw "Unexpected installed identity channel: $($metadata.channel)"
    }
    if ($metadata.registrationMode -ceq 'classic') {
        $inproc = Get-ItemProperty -LiteralPath $inprocKey
        $expectedDll = Join-Path $installDir 'windshare_shell.dll'
        if ($inproc.'(default)' -ine $expectedDll) {
            throw "CLSID InprocServer32 = '$($inproc.'(default)')', expected '$expectedDll'"
        }
        if ($inproc.ThreadingModel -cne 'Apartment') {
            throw "CLSID ThreadingModel = '$($inproc.ThreadingModel)', expected 'Apartment'"
        }
        foreach ($verbKey in @($fileVerbKey, $dirVerbKey)) {
            $verb = Get-ItemProperty -LiteralPath $verbKey
            if ($verb.ExplorerCommandHandler -ine $releaseClsid) {
                throw "$verbKey ExplorerCommandHandler = '$($verb.ExplorerCommandHandler)', expected '$releaseClsid'"
            }
            if ($verb.MultiSelectModel -cne 'Player') {
                throw "$verbKey MultiSelectModel = '$($verb.MultiSelectModel)', expected 'Player'"
            }
        }
        Test-ComExplorerCommand -ExpectedIconPath (Join-Path $installDir 'windshare.ico') -ExpectedClsid $releaseClsid
    }

    Write-Output 'event=desktop_smoke_uninstall_start'
    $uninstaller = Join-Path $installDir 'unins000.exe'
    $uninstallProc = Start-Process -FilePath $uninstaller `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') `
        -Wait -PassThru
    if ($uninstallProc.ExitCode -ne 0) {
        throw "Silent uninstall failed with exit code $($uninstallProc.ExitCode)"
    }
    $installed = $false

    # Inno Setup's uninstaller copies itself to %TEMP% and finishes cleanup asynchronously after exit.
    Wait-Until { -not (Test-Path -LiteralPath $windshareExe) } 30 'windshare.exe removal'
    Wait-Until { -not (Test-Path -LiteralPath $uninstallRegKey) } 30 'uninstall registry cleanup'
    if ($metadata.registrationMode -ceq 'classic') {
        foreach ($regKey in @($clsidKey, $fileVerbKey, $dirVerbKey)) {
            Wait-Until { -not (Test-Path -LiteralPath $regKey) } 15 "registry cleanup ($regKey)"
        }
    }
    Write-Output "event=desktop_smoke_passed version=$Version arch=$Arch mode=$($metadata.registrationMode)"
} finally {
    if ($installed) {
        $uninstaller = Join-Path $installDir 'unins000.exe'
        if (Test-Path -LiteralPath $uninstaller -PathType Leaf) {
            try {
                Start-Process -FilePath $uninstaller -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') -Wait | Out-Null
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
