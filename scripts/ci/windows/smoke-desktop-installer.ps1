[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$AssetsDir,
    [string]$Version = '',
    [string]$CommitSHA = '',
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
$expectedWindVersion = $null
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
    if ($CommitSHA -cnotmatch '^[0-9a-f]{40}$') {
        throw "Invalid release commit SHA: $CommitSHA"
    }
    $installerName = "windshare-desktop-$Version-windows-$Arch.exe"
    $expectedWindVersion = "wind $Version ($CommitSHA)"
} else {
    if (-not [string]::IsNullOrWhiteSpace($CommitSHA)) {
        throw '-CommitSHA requires -Version'
    }
    if ($Channel -ceq 'release') {
        throw 'Release smoke verification requires -Version and -CommitSHA'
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

$isRelease = $Channel -ceq 'release'
$expectedClsid = if ($isRelease) { '{C4C39339-1ADE-4A87-AE3F-20DB91EAC9A1}' } else { '{E09C97A5-7670-4317-877F-D14DBF33C9AB}' }
$expectedVerbKey = if ($isRelease) { 'WindShare.Share' } else { 'WindShare.Share.Development' }
$expectedAppId = if ($isRelease) { '{4B8359A6-9125-42F7-B7C5-8E77492E8C0B}' } else { '{9A4C1F58-53D4-4A6D-94B0-2D6B8E5B31C2}' }
$expectedDescription = if ($isRelease) { 'WindShare' } else { 'WindShare (Development)' }

$clsidKey = "HKCU:\Software\Classes\CLSID\$expectedClsid"
$inprocKey = "$clsidKey\InprocServer32"
$allFsVerbKey = "HKCU:\Software\Classes\AllFilesystemObjects\shell\$expectedVerbKey"
$legacyFileVerbKey = "HKCU:\Software\Classes\*\shell\$expectedVerbKey"
$legacyDirVerbKey = "HKCU:\Software\Classes\Directory\shell\$expectedVerbKey"
$uninstallRegKey = "HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\${expectedAppId}_is1"

$pwshPath = [IO.Path]::GetFullPath((Get-Process -Id $PID).Path)

function Wait-Until([scriptblock]$Condition, [int]$TimeoutSeconds, [string]$Label) {
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if (& $Condition) { return }
        Start-Sleep -Milliseconds 250
    }
    throw "Timed out waiting for: $Label"
}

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

function Start-EnvBroadcastListener([string]$EventLogFile, [string]$ReadyFile) {
    # Listen on a hidden top-level Win32 window (HWND_BROADCAST skips HWND_MESSAGE windows)
    # and snapshot HKCU\Environment\Path at the instant WM_SETTINGCHANGE("Environment") arrives.
    $listenerScript = @'
param([string]$EventLogFile, [string]$ReadyFile)
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @"
using System;
using System.IO;
using System.Runtime.InteropServices;
using System.Text;
using Microsoft.Win32;

public static class EnvBroadcastWatcher {
    const uint WM_SETTINGCHANGE = 0x001A;

    [UnmanagedFunctionPointer(CallingConvention.StdCall)]
    delegate IntPtr WndProcDelegate(IntPtr hWnd, uint msg, IntPtr wParam, IntPtr lParam);

    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    struct WNDCLASSW {
        public uint style;
        public WndProcDelegate lpfnWndProc;
        public int cbClsExtra;
        public int cbWndExtra;
        public IntPtr hInstance;
        public IntPtr hIcon;
        public IntPtr hCursor;
        public IntPtr hbrBackground;
        public string lpszMenuName;
        public string lpszClassName;
    }

    [StructLayout(LayoutKind.Sequential)]
    struct MSG {
        public IntPtr hwnd;
        public uint message;
        public IntPtr wParam;
        public IntPtr lParam;
        public uint time;
        public int ptX;
        public int ptY;
    }

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode)]
    static extern IntPtr GetModuleHandleW(string lpModuleName);

    [DllImport("user32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    static extern ushort RegisterClassW(ref WNDCLASSW lpWndClass);

    [DllImport("user32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    static extern IntPtr CreateWindowExW(
        uint dwExStyle, string lpClassName, string lpWindowName, uint dwStyle,
        int x, int y, int nWidth, int nHeight,
        IntPtr hWndParent, IntPtr hMenu, IntPtr hInstance, IntPtr lpParam);

    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    static extern IntPtr DefWindowProcW(IntPtr hWnd, uint msg, IntPtr wParam, IntPtr lParam);

    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    static extern int GetMessageW(out MSG lpMsg, IntPtr hWnd, uint wMsgFilterMin, uint wMsgFilterMax);

    [DllImport("user32.dll")]
    static extern bool TranslateMessage(ref MSG lpMsg);

    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    static extern IntPtr DispatchMessageW(ref MSG lpMsg);

    static string _logFile;
    static WndProcDelegate _wndProc;

    static string ReadRawUserPath() {
        using (var key = Registry.CurrentUser.OpenSubKey("Environment", false)) {
            if (key == null) return "";
            object raw = key.GetValue("Path", "", RegistryValueOptions.DoNotExpandEnvironmentNames);
            return raw == null ? "" : raw.ToString();
        }
    }

    static IntPtr HandleMessage(IntPtr hWnd, uint msg, IntPtr wParam, IntPtr lParam) {
        if (msg == WM_SETTINGCHANGE && lParam != IntPtr.Zero) {
            string section = Marshal.PtrToStringUni(lParam);
            if (string.Equals(section, "Environment", StringComparison.OrdinalIgnoreCase)) {
                string rawPath = ReadRawUserPath();
                string encoded = Convert.ToBase64String(Encoding.UTF8.GetBytes(rawPath));
                File.AppendAllText(_logFile, encoded + Environment.NewLine, Encoding.ASCII);
            }
        }
        return DefWindowProcW(hWnd, msg, wParam, lParam);
    }

    public static void Run(string logFile, string readyFile) {
        _logFile = logFile;
        _wndProc = HandleMessage;
        IntPtr hInstance = GetModuleHandleW(null);
        string className = "WindShareSmokeEnvWatcher_" + Guid.NewGuid().ToString("N");
        var wc = new WNDCLASSW {
            lpfnWndProc = _wndProc,
            hInstance = hInstance,
            lpszClassName = className
        };
        if (RegisterClassW(ref wc) == 0) {
            throw new InvalidOperationException("RegisterClassW failed: " + Marshal.GetLastWin32Error());
        }
        IntPtr hwnd = CreateWindowExW(0, className, className, 0, 0, 0, 0, 0, IntPtr.Zero, IntPtr.Zero, hInstance, IntPtr.Zero);
        if (hwnd == IntPtr.Zero) {
            throw new InvalidOperationException("CreateWindowExW failed: " + Marshal.GetLastWin32Error());
        }
        File.WriteAllText(readyFile, "ready", Encoding.ASCII);
        MSG msg;
        while (GetMessageW(out msg, IntPtr.Zero, 0, 0) > 0) {
            TranslateMessage(ref msg);
            DispatchMessageW(ref msg);
        }
    }
}
"@
[EnvBroadcastWatcher]::Run($EventLogFile, $ReadyFile)
'@
    $scriptFile = Join-Path $env:TEMP ("windshare-env-watcher-" + [Guid]::NewGuid().ToString('N') + '.ps1')
    Set-Content -LiteralPath $scriptFile -Value $listenerScript -Encoding utf8
    $proc = Start-Process -FilePath $pwshPath `
        -ArgumentList @('-NoLogo', '-NoProfile', '-NonInteractive', '-File', "`"$scriptFile`"", '-EventLogFile', "`"$EventLogFile`"", '-ReadyFile', "`"$ReadyFile`"") `
        -PassThru -WindowStyle Hidden
    Wait-Until {
        if ($proc.HasExited) { throw "Env broadcast watcher exited prematurely with code $($proc.ExitCode)" }
        Test-Path -LiteralPath $ReadyFile -PathType Leaf
    } 15 'env broadcast watcher ready'
    return [pscustomobject]@{ Process = $proc; ScriptFile = $scriptFile; ReadyFile = $ReadyFile; EventLogFile = $EventLogFile }
}

function Stop-EnvBroadcastListener($Listener) {
    if ($null -eq $Listener) { return }
    try {
        if (-not $Listener.Process.HasExited) {
            Stop-Process -Id $Listener.Process.Id -Force -ErrorAction SilentlyContinue
            $Listener.Process.WaitForExit(5000) | Out-Null
        }
    } catch {}
    foreach ($f in @($Listener.ScriptFile, $Listener.ReadyFile, $Listener.EventLogFile)) {
        if ($f -and (Test-Path -LiteralPath $f)) {
            Remove-Item -LiteralPath $f -Force -ErrorAction SilentlyContinue
        }
    }
}

function Get-EnvBroadcastSnapshots($Listener) {
    if ($null -eq $Listener -or -not (Test-Path -LiteralPath $Listener.EventLogFile -PathType Leaf)) {
        return @()
    }
    $lines = @(Get-Content -LiteralPath $Listener.EventLogFile -ErrorAction SilentlyContinue | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
    return @(foreach ($line in $lines) {
        [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($line.Trim()))
    })
}

function Get-EnvBroadcastSnapshotCount($Listener) {
    return @(Get-EnvBroadcastSnapshots $Listener).Count
}

function Test-RawPathContainsDir([string]$RawPath, [string]$Dir) {
    if ([string]::IsNullOrEmpty($RawPath)) { return $false }
    $target = Get-NormalizedPathEntry $Dir
    return @($RawPath.Split(';') | Where-Object {
        -not [string]::IsNullOrWhiteSpace($_) -and (Get-NormalizedPathEntry $_) -ceq $target
    }).Count -gt 0
}

function Wait-EnvBroadcastWithPathState($Listener, [int]$StartIndex, [string]$Dir, [bool]$ExpectedPresent, [string]$Label) {
    Wait-Until {
        $snapshots = @(Get-EnvBroadcastSnapshots $Listener)
        if ($snapshots.Count -le $StartIndex) { return $false }
        for ($i = $StartIndex; $i -lt $snapshots.Count; $i++) {
            if ((Test-RawPathContainsDir $snapshots[$i] $Dir) -eq $ExpectedPresent) {
                return $true
            }
        }
        return $false
    } 15 $Label
}

function Test-ComAndShellContextMenu([string]$ExpectedIconPath, [string]$ExpectedClsid, [string]$FixtureDir) {
    # Probe both direct COM activation and real Windows Shell IContextMenu resolution in an
    # isolated child process so DLL mappings are released before later assertions.
    $probeScript = @'
param([string]$ExpectedIcon, [string]$ExpectedClsid, [string]$FixtureDir)
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @"
using System;
using System.Collections.Generic;
using System.IO;
using System.Runtime.InteropServices;
using System.Text;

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

[ComImport, Guid("000214E6-0000-0000-C000-000000000046"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
public interface IShellFolderProbe {
    int ParseDisplayName(IntPtr hwnd, IntPtr pbc, [MarshalAs(UnmanagedType.LPWStr)] string pszDisplayName, out uint pchEaten, out IntPtr ppidl, ref uint pdwAttributes);
    int EnumObjects(IntPtr hwnd, uint grfFlags, out IntPtr ppenumIDList);
    int BindToObject(IntPtr pidl, IntPtr pbc, ref Guid riid, out IntPtr ppv);
    int BindToStorage(IntPtr pidl, IntPtr pbc, ref Guid riid, out IntPtr ppv);
    int CompareIDs(IntPtr lParam, IntPtr pidl1, IntPtr pidl2);
    int CreateViewObject(IntPtr hwndOwner, ref Guid riid, out IntPtr ppv);
    int GetAttributesOf(uint cidl, [MarshalAs(UnmanagedType.LPArray)] IntPtr[] apidl, ref uint rgfInOut);
    int GetUIObjectOf(IntPtr hwndOwner, uint cidl, [MarshalAs(UnmanagedType.LPArray)] IntPtr[] apidl, ref Guid riid, IntPtr rgfReserved, out IntPtr ppv);
    int GetDisplayNameOf(IntPtr pidl, uint uFlags, IntPtr pName);
    int SetNameOf(IntPtr hwnd, IntPtr pidl, [MarshalAs(UnmanagedType.LPWStr)] string pszName, uint uFlags, out IntPtr ppidlOut);
}

[ComImport, Guid("000214E4-0000-0000-C000-000000000046"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
public interface IContextMenuProbe {
    int QueryContextMenu(IntPtr hmenu, uint indexMenu, uint idCmdFirst, uint idCmdLast, uint uFlags);
    int InvokeCommand(IntPtr pici);
    int GetCommandString(UIntPtr idCmd, uint uType, IntPtr pReserved, IntPtr pszName, uint cchMax);
}

public static class WindShareShellProbe {
    [DllImport("shell32.dll", CharSet = CharSet.Unicode)]
    static extern int SHParseDisplayName(string pszName, IntPtr pbc, out IntPtr ppidl, uint sfgaoIn, out uint psfgaoOut);

    [DllImport("shell32.dll")]
    static extern int SHBindToParent(IntPtr pidl, ref Guid riid, out IntPtr ppv, out IntPtr ppidlLast);

    [DllImport("shell32.dll")]
    static extern void ILFree(IntPtr pidl);

    [DllImport("user32.dll")]
    static extern IntPtr CreatePopupMenu();

    [DllImport("user32.dll")]
    static extern bool DestroyMenu(IntPtr hMenu);

    [DllImport("user32.dll")]
    static extern int GetMenuItemCount(IntPtr hMenu);

    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    static extern int GetMenuStringW(IntPtr hMenu, uint uIDItem, StringBuilder lpString, int nMaxCount, uint uFlag);

    const uint MF_BYPOSITION = 0x00000400;
    const uint CMF_NORMAL = 0x00000000;

    public static string[] InspectCom(string clsidText) {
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
            uint state;
            int hrState = cmd.GetState(IntPtr.Zero, true, out state);
            if (hrState != 0) throw new COMException("GetState failed", hrState);
            uint flags;
            int hrFlags = cmd.GetFlags(out flags);
            if (hrFlags != 0) throw new COMException("GetFlags failed", hrFlags);
            return new[] {
                title,
                icon,
                canonical.ToString("B").ToUpperInvariant(),
                state.ToString(),
                flags.ToString()
            };
        } finally {
            Marshal.FinalReleaseComObject(instance);
        }
    }

    public static string[] QueryShellMenuLabels(string parentDir, string[] childNames) {
        Guid iidShellFolder = new Guid("000214E6-0000-0000-C000-000000000046");
        Guid iidContextMenu = new Guid("000214E4-0000-0000-C000-000000000046");
        var fullPidls = new List<IntPtr>();
        var childPidls = new List<IntPtr>();
        IShellFolderProbe parentFolder = null;
        IntPtr parentFolderPtr = IntPtr.Zero;
        IntPtr contextMenuPtr = IntPtr.Zero;
        IntPtr hmenu = IntPtr.Zero;
        try {
            foreach (string name in childNames) {
                string fullPath = Path.Combine(parentDir, name);
                IntPtr pidl;
                uint sfgaoOut;
                int hrParse = SHParseDisplayName(fullPath, IntPtr.Zero, out pidl, 0, out sfgaoOut);
                if (hrParse != 0) throw new COMException("SHParseDisplayName failed for " + fullPath, hrParse);
                fullPidls.Add(pidl);

                IntPtr folderPtr;
                IntPtr childPidl;
                int hrBind = SHBindToParent(pidl, ref iidShellFolder, out folderPtr, out childPidl);
                if (hrBind != 0) throw new COMException("SHBindToParent failed for " + fullPath, hrBind);
                if (parentFolder == null) {
                    parentFolderPtr = folderPtr;
                    parentFolder = (IShellFolderProbe)Marshal.GetObjectForIUnknown(folderPtr);
                } else {
                    Marshal.Release(folderPtr);
                }
                childPidls.Add(childPidl);
            }
            int hrUi = parentFolder.GetUIObjectOf(IntPtr.Zero, (uint)childPidls.Count, childPidls.ToArray(), ref iidContextMenu, IntPtr.Zero, out contextMenuPtr);
            if (hrUi != 0) throw new COMException("GetUIObjectOf(IContextMenu) failed", hrUi);
            var menu = (IContextMenuProbe)Marshal.GetObjectForIUnknown(contextMenuPtr);
            hmenu = CreatePopupMenu();
            if (hmenu == IntPtr.Zero) throw new InvalidOperationException("CreatePopupMenu failed");
            int hrQuery = menu.QueryContextMenu(hmenu, 0, 1, 0x7FFF, CMF_NORMAL);
            if (hrQuery < 0) throw new COMException("QueryContextMenu failed", hrQuery);
            int count = GetMenuItemCount(hmenu);
            var labels = new List<string>();
            for (uint i = 0; i < count; i++) {
                var sb = new StringBuilder(512);
                if (GetMenuStringW(hmenu, i, sb, sb.Capacity, MF_BYPOSITION) > 0) {
                    labels.Add(sb.ToString().Replace("&", ""));
                }
            }
            return labels.ToArray();
        } finally {
            if (hmenu != IntPtr.Zero) DestroyMenu(hmenu);
            if (contextMenuPtr != IntPtr.Zero) Marshal.Release(contextMenuPtr);
            if (parentFolderPtr != IntPtr.Zero) Marshal.Release(parentFolderPtr);
            foreach (IntPtr pidl in fullPidls) ILFree(pidl);
        }
    }
}
"@
$com = [WindShareShellProbe]::InspectCom($ExpectedClsid)
$validTitles = @('Share with WindShare', '用 WindShare 分享')
if ($com[0] -notin $validTitles) {
    throw "Unexpected Explorer command title: $($com[0])"
}
if ($com[1] -ine $ExpectedIcon) {
    throw "Unexpected Explorer command icon: $($com[1]) (expected $ExpectedIcon)"
}
if ($com[2] -cne $ExpectedClsid.ToUpperInvariant()) {
    throw "Unexpected Explorer command canonical CLSID: $($com[2])"
}
# ECS_HIDDEN = 2 when IShellItemArray is null; ECF_DEFAULT = 0.
if ($com[3] -cne '2') {
    throw "Unexpected Explorer command GetState(null): $($com[3]) (expected 2 / ECS_HIDDEN)"
}
if ($com[4] -cne '0') {
    throw "Unexpected Explorer command GetFlags(): $($com[4]) (expected 0 / ECF_DEFAULT)"
}

# Verify Windows Shell itself resolves the AllFilesystemObjects verb for mixed file+folder
# selections and >15-item multi-selections (MultiSelectModel=Player).
$mixedLabels = [WindShareShellProbe]::QueryShellMenuLabels($FixtureDir, @('sample-01.txt', 'sample-folder'))
if (-not ($mixedLabels | Where-Object { $_ -in $validTitles })) {
    throw "Windows Shell mixed file+folder menu missing WindShare verb (labels: $($mixedLabels -join ', '))"
}
$multiNames = @(1..16 | ForEach-Object { "sample-$('{0:D2}' -f $_).txt" })
$multiLabels = [WindShareShellProbe]::QueryShellMenuLabels($FixtureDir, $multiNames)
if (-not ($multiLabels | Where-Object { $_ -in $validTitles })) {
    throw "Windows Shell 16-file multi-selection menu missing WindShare verb (labels: $($multiLabels -join ', '))"
}
Write-Output "event=desktop_com_and_shell_probe_passed title=$($com[0]) clsid=$($com[2]) mixed_count=$($mixedLabels.Count) multi16_count=$($multiLabels.Count)"
'@
    $probeFile = Join-Path $env:TEMP ("windshare-com-probe-" + [Guid]::NewGuid().ToString('N') + '.ps1')
    try {
        Set-Content -LiteralPath $probeFile -Value $probeScript -Encoding utf8
        & $pwshPath -NoLogo -NoProfile -NonInteractive -STA -File $probeFile `
            -ExpectedIcon $ExpectedIconPath -ExpectedClsid $ExpectedClsid -FixtureDir $FixtureDir
        if ($LASTEXITCODE -ne 0) {
            throw "COM and Windows Shell context menu probe failed with exit code $LASTEXITCODE"
        }
    } finally {
        if (Test-Path -LiteralPath $probeFile) {
            Remove-Item -LiteralPath $probeFile -Force
        }
    }
}

function Get-NormalizedPathEntry([string]$Entry) {
    $trimmed = $Entry.Trim()
    if ($trimmed.Length -ge 2 -and $trimmed.StartsWith('"') -and $trimmed.EndsWith('"')) {
        $trimmed = $trimmed.Substring(1, $trimmed.Length - 2)
    }
    $expanded = [Environment]::ExpandEnvironmentVariables($trimmed).Trim()
    while ($expanded.Length -gt 3 -and $expanded.EndsWith('\')) {
        $expanded = $expanded.Substring(0, $expanded.Length - 1)
    }
    return $expanded.ToLowerInvariant()
}

function Get-RawUserPathState {
    $envKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $false)
    try {
        if ($null -eq $envKey) {
            return [pscustomobject]@{ Exists = $false; Value = '' }
        }
        $raw = $envKey.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        if ($null -eq $raw) {
            return [pscustomobject]@{ Exists = $false; Value = '' }
        }
        return [pscustomobject]@{ Exists = $true; Value = [string]$raw }
    } finally {
        if ($null -ne $envKey) { $envKey.Dispose() }
    }
}

function Get-UserPathMatchCount([string]$Dir) {
    $state = Get-RawUserPathState
    if ([string]::IsNullOrEmpty($state.Value)) { return 0 }
    $target = Get-NormalizedPathEntry $Dir
    return @($state.Value.Split(';') | Where-Object {
        -not [string]::IsNullOrWhiteSpace($_) -and (Get-NormalizedPathEntry $_) -ceq $target
    }).Count
}

function Add-SmokeUserPathEntry([string]$Dir) {
    $envKey = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
    try {
        $raw = $envKey.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $current = if ($null -eq $raw) { '' } else { [string]$raw }
        $next = if ([string]::IsNullOrEmpty($current)) {
            $Dir
        } elseif ($current.EndsWith(';')) {
            $current + $Dir
        } else {
            $current + ';' + $Dir
        }
        $envKey.SetValue('Path', $next, [Microsoft.Win32.RegistryValueKind]::ExpandString)
    } finally {
        if ($null -ne $envKey) { $envKey.Dispose() }
    }
}

function Remove-SmokeUserPathEntry([string]$Dir, [bool]$DeleteIfEmpty) {
    $envKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    try {
        if ($null -eq $envKey) { return }
        $raw = $envKey.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        if ($null -eq $raw) { return }
        $target = Get-NormalizedPathEntry $Dir
        $changed = $false
        $kept = New-Object System.Collections.Generic.List[string]
        foreach ($entry in ([string]$raw).Split(';')) {
            if ([string]::IsNullOrWhiteSpace($entry)) { continue }
            if ((Get-NormalizedPathEntry $entry) -ceq $target) {
                $changed = $true
                continue
            }
            $kept.Add($entry)
        }
        if (-not $changed) { return }
        if ($kept.Count -eq 0 -and $DeleteIfEmpty) {
            $envKey.DeleteValue('Path', $false)
        } else {
            $envKey.SetValue('Path', ($kept -join ';'), [Microsoft.Win32.RegistryValueKind]::ExpandString)
        }
    } finally {
        if ($null -ne $envKey) { $envKey.Dispose() }
    }
}

function Get-ManagedUserPathRecord([string]$UninstallRegPath) {
    if (-not (Test-Path -LiteralPath $UninstallRegPath)) { return $null }
    $props = Get-ItemProperty -LiteralPath $UninstallRegPath
    $prop = $props.PSObject.Properties['WindShareManagedPathDir']
    if ($null -eq $prop) { return $null }
    return [string]$prop.Value
}

$smokeRoot = Join-Path ([IO.Path]::GetTempPath()) ('windshare-desktop-smoke-' + [Guid]::NewGuid().ToString('N'))
# Deliberately include a space in the install path to verify quoting across Inno Setup, COM, and scripts.
$installDir = Join-Path $smokeRoot 'WindShare App'
$upgradedCliDir = Join-Path $smokeRoot 'Upgraded CLI'
$sharedPathDir = Join-Path $smokeRoot 'Shared Tools'
$activeInstallDir = $installDir
$fixtureDir = Join-Path $smokeRoot 'shell-fixtures'
New-Item -ItemType Directory -Path $fixtureDir -Force | Out-Null
New-Item -ItemType Directory -Path (Join-Path $fixtureDir 'sample-folder') -Force | Out-Null
1..16 | ForEach-Object {
    Set-Content -LiteralPath (Join-Path $fixtureDir ("sample-{0:D2}.txt" -f $_)) -Value "fixture $_" -Encoding ascii
}

$installed = $false
$dllLockHelper = $null
$exeLockHelper = $null
$envBroadcastListener = $null
$hadPreExistingUserPathValue = (Get-RawUserPathState).Exists
$tempStaleDirs = @(
    (Join-Path $env:LOCALAPPDATA 'Temp'),
    [IO.Path]::GetTempPath()
) | Where-Object { -not [string]::IsNullOrWhiteSpace($_) } |
    ForEach-Object {
        $full = [IO.Path]::GetFullPath($_)
        if ($full.Length -gt 3) { $full.TrimEnd('\') } else { $full }
    } |
    Select-Object -Unique
$tempStaleBefore = @(foreach ($dir in $tempStaleDirs) {
    Get-ChildItem -LiteralPath $dir -Filter 'windshare-shell-stale*.old' -ErrorAction SilentlyContinue | Select-Object -ExpandProperty FullName
})

try {
    $envBroadcastListener = Start-EnvBroadcastListener `
        -EventLogFile (Join-Path $smokeRoot 'env-broadcasts.log') `
        -ReadyFile (Join-Path $smokeRoot 'env-watcher.ready')

    # Pre-seed $installDir into user PATH to verify unchecking addtopath never removes
    # a pre-existing user or standalone-CLI PATH entry.
    Add-SmokeUserPathEntry $installDir
    if ((Get-UserPathMatchCount $installDir) -ne 1) {
        throw "Failed to pre-seed smoke install directory in user PATH: $installDir"
    }

    Write-Output "event=desktop_smoke_install_start installer=$installerName channel=$Channel dir=$installDir"
    $installProc = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$installDir`"", '/TASKS=contextmenu') `
        -Wait -PassThru
    if ($installProc.ExitCode -ne 0) {
        throw "Silent install failed with exit code $($installProc.ExitCode)"
    }
    $installed = $true
    if ((Get-UserPathMatchCount $installDir) -ne 1) {
        throw "Unchecked addtopath unexpectedly removed pre-existing user PATH entry: $installDir"
    }
    $managedRecord = Get-ManagedUserPathRecord $uninstallRegKey
    if (-not [string]::IsNullOrEmpty($managedRecord)) {
        throw "Pre-existing user PATH entry was unexpectedly marked installer-managed: '$managedRecord'"
    }

    $requiredFiles = @(
        'windshare.exe',
        'windshare_host.dll',
        'windshare_shell.dll',
        'wind.exe',
        'windshare.ico',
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

    $windshareExe = Join-Path $installDir 'windshare.exe'
    $versionInfo = [Diagnostics.FileVersionInfo]::GetVersionInfo($windshareExe)
    if ($expectedFileVersion -and ($versionInfo.FileVersion -cne $expectedFileVersion)) {
        throw "windshare.exe FileVersion = '$($versionInfo.FileVersion)', expected '$expectedFileVersion'"
    }
    if ($versionInfo.ProductName -cne 'WindShare') {
        throw "windshare.exe ProductName = '$($versionInfo.ProductName)', expected 'WindShare'"
    }
    if ($versionInfo.FileDescription -cne $expectedDescription) {
        throw "windshare.exe FileDescription = '$($versionInfo.FileDescription)', expected '$expectedDescription'"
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
    if ($expectedWindVersion) {
        if ($actualWindVersion -cne $expectedWindVersion) {
            throw "Installed wind.exe --version = '$actualWindVersion', expected '$expectedWindVersion'"
        }
    } elseif (-not $actualWindVersion.StartsWith('wind ')) {
        throw "Unexpected wind.exe --version output: '$actualWindVersion'"
    }

    if ($RegistrationMode -ceq 'classic') {
        foreach ($forbidden in @('identity', 'Assets', 'resources.pri', 'identity.msix', 'register-identity.ps1')) {
            if (Test-Path -LiteralPath (Join-Path $installDir $forbidden)) {
                throw "Unexpected non-classic artifact installed in classic mode: $forbidden"
            }
        }
        $inproc = Get-ItemProperty -LiteralPath $inprocKey
        $expectedDll = Join-Path $installDir 'windshare_shell.dll'
        if ($inproc.'(default)' -ine $expectedDll) {
            throw "CLSID InprocServer32 = '$($inproc.'(default)')', expected '$expectedDll'"
        }
        if ($inproc.ThreadingModel -cne 'Apartment') {
            throw "CLSID ThreadingModel = '$($inproc.ThreadingModel)', expected 'Apartment'"
        }
        $verb = Get-ItemProperty -LiteralPath $allFsVerbKey
        if ($verb.ExplorerCommandHandler -ine $expectedClsid) {
            throw "$allFsVerbKey ExplorerCommandHandler = '$($verb.ExplorerCommandHandler)', expected '$expectedClsid'"
        }
        if ($verb.MultiSelectModel -cne 'Player') {
            throw "$allFsVerbKey MultiSelectModel = '$($verb.MultiSelectModel)', expected 'Player'"
        }
        foreach ($legacyKey in @($legacyFileVerbKey, $legacyDirVerbKey)) {
            if (Test-Path -LiteralPath $legacyKey) {
                throw "Unexpected legacy split shell verb key present: $legacyKey"
            }
        }
        Test-ComAndShellContextMenu `
            -ExpectedIconPath (Join-Path $installDir 'windshare.ico') `
            -ExpectedClsid $expectedClsid `
            -FixtureDir $fixtureDir
    } elseif ($RegistrationMode -ceq 'sparse-msix') {
        foreach ($msixFile in @('identity\identity.json', 'resources.pri', 'register-identity.ps1')) {
            if (-not (Test-Path -LiteralPath (Join-Path $installDir $msixFile) -PathType Leaf)) {
                throw "Missing sparse-msix installed file: $msixFile"
            }
        }
        if (Test-Path -LiteralPath (Join-Path $installDir 'identity\windshare.manifest')) {
            throw 'Unexpected build-time identity\windshare.manifest installed in sparse-msix mode'
        }
        $assetsDirInstalled = Join-Path $installDir 'Assets'
        $assetPngs = @(Get-ChildItem -LiteralPath $assetsDirInstalled -Filter '*.png' -File -ErrorAction SilentlyContinue)
        if ($assetPngs.Count -eq 0) {
            throw "Missing visual PNG assets under $assetsDirInstalled"
        }
        $assetIcos = @(Get-ChildItem -LiteralPath $assetsDirInstalled -Filter '*.ico' -File -ErrorAction SilentlyContinue)
        if ($assetIcos.Count -gt 0) {
            throw "Unexpected duplicate .ico files under ${assetsDirInstalled}: $($assetIcos.Name -join ', ')"
        }
        $metadata = Get-Content -LiteralPath (Join-Path $installDir 'identity\identity.json') -Raw | ConvertFrom-Json
        if ($metadata.channel -cne $Channel) {
            throw "Unexpected installed identity channel: $($metadata.channel) (expected $Channel)"
        }
        if ($metadata.registrationMode -cne 'sparse-msix') {
            throw "Unexpected installed registrationMode: $($metadata.registrationMode) (expected sparse-msix)"
        }
        if ($metadata.sparsePackageMode -ceq 'signed-msix') {
            if (-not (Test-Path -LiteralPath (Join-Path $installDir 'identity.msix') -PathType Leaf)) {
                throw 'Missing identity.msix in signed-msix install'
            }
            if (Test-Path -LiteralPath (Join-Path $installDir 'identity\AppxManifest.xml')) {
                throw 'Unexpected loose identity\AppxManifest.xml in signed-msix install'
            }
        } elseif ($metadata.sparsePackageMode -ceq 'development-manifest') {
            if (-not (Test-Path -LiteralPath (Join-Path $installDir 'identity\AppxManifest.xml') -PathType Leaf)) {
                throw 'Missing identity\AppxManifest.xml in development-manifest install'
            }
            if (Test-Path -LiteralPath (Join-Path $installDir 'identity.msix')) {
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

    # Verify installer-owned PATH lifecycle: selecting addtopath adds and records ownership,
    # and later unchecking addtopath removes only the installer-managed entry.
    Write-Output 'event=desktop_smoke_path_ownership_start'
    Remove-SmokeUserPathEntry -Dir $installDir -DeleteIfEmpty (-not $hadPreExistingUserPathValue)
    $envEventsBeforeEnable = Get-EnvBroadcastSnapshotCount $envBroadcastListener
    $enablePathProc = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$installDir`"", '/TASKS=contextmenu,addtopath') `
        -Wait -PassThru
    if ($enablePathProc.ExitCode -ne 0) {
        throw "Silent upgrade enabling addtopath failed with exit code $($enablePathProc.ExitCode)"
    }
    if ((Get-UserPathMatchCount $installDir) -ne 1) {
        throw "Enabling addtopath did not add $installDir to user PATH"
    }
    Wait-EnvBroadcastWithPathState -Listener $envBroadcastListener -StartIndex $envEventsBeforeEnable -Dir $installDir -ExpectedPresent $true -Label 'WM_SETTINGCHANGE("Environment") after enabling addtopath'
    $managedRecord = Get-ManagedUserPathRecord $uninstallRegKey
    if ($managedRecord -ine $installDir) {
        throw "WindShareManagedPathDir = '$managedRecord', expected '$installDir'"
    }

    $envEventsBeforeDisable = Get-EnvBroadcastSnapshotCount $envBroadcastListener
    $disablePathProc = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$installDir`"", '/TASKS=contextmenu') `
        -Wait -PassThru
    if ($disablePathProc.ExitCode -ne 0) {
        throw "Silent upgrade disabling addtopath failed with exit code $($disablePathProc.ExitCode)"
    }
    if ((Get-UserPathMatchCount $installDir) -ne 0) {
        throw "Unchecking addtopath did not remove installer-managed user PATH entry: $installDir"
    }
    Wait-EnvBroadcastWithPathState -Listener $envBroadcastListener -StartIndex $envEventsBeforeDisable -Dir $installDir -ExpectedPresent $false -Label 'WM_SETTINGCHANGE("Environment") after disabling addtopath'
    $managedRecord = Get-ManagedUserPathRecord $uninstallRegKey
    if (-not [string]::IsNullOrEmpty($managedRecord)) {
        throw "WindShareManagedPathDir was not cleared after removing managed PATH: '$managedRecord'"
    }

    # Verify silent upgrade refuses cleanly without killing active processes or mutating PATH/files
    # when windshare.exe, windshare_host.dll, or the bundled wind.exe CLI is in use.
    $hostDll = Join-Path $installDir 'windshare_host.dll'
    foreach ($guardTarget in @(
        @{ Name = 'windshare.exe'; Path = $windshareExe; Ready = 'upgrade-exe-lock.ready' },
        @{ Name = 'windshare_host.dll'; Path = $hostDll; Ready = 'upgrade-host-lock.ready' },
        @{ Name = 'wind.exe'; Path = $windExe; Ready = 'upgrade-wind-lock.ready' }
    )) {
        Write-Output "event=desktop_smoke_running_app_upgrade_guard_start binary=$($guardTarget.Name)"
        $exeLockHelper = Start-LockHelper -Mode 'file' -TargetPath $guardTarget.Path -ReadyFile (Join-Path $smokeRoot $guardTarget.Ready)
        $blockedUpgrade = Start-Process -FilePath $installerPath `
            -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$installDir`"", '/TASKS=contextmenu,addtopath') `
            -Wait -PassThru
        if ($blockedUpgrade.ExitCode -eq 0) {
            throw "Silent upgrade unexpectedly succeeded while $($guardTarget.Name) was in use"
        }
        if ($exeLockHelper.Process.HasExited) {
            throw "Silent upgrade terminated process holding $($guardTarget.Name)"
        }
        if ((Get-UserPathMatchCount $installDir) -ne 0) {
            throw "Aborted upgrade modified user PATH while $($guardTarget.Name) was in use"
        }
        $managedRecord = Get-ManagedUserPathRecord $uninstallRegKey
        if (-not [string]::IsNullOrEmpty($managedRecord)) {
            throw "Aborted upgrade recorded managed user PATH while $($guardTarget.Name) was in use: '$managedRecord'"
        }
        Stop-LockHelper $exeLockHelper
        $exeLockHelper = $null
    }

    # Verify non-admin upgrade succeeds while Explorer holds windshare_shell.dll mapped via LoadLibraryW,
    # and re-enables installer-managed PATH so uninstall verifies PATH cleanup too.
    Write-Output 'event=desktop_smoke_locked_dll_upgrade_start'
    $shellDll = Join-Path $installDir 'windshare_shell.dll'
    $dllLockHelper = Start-LockHelper -Mode 'dll' -TargetPath $shellDll -ReadyFile (Join-Path $smokeRoot 'dll-lock-upgrade.ready')
    $upgradeProc = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$installDir`"", '/TASKS=contextmenu,addtopath') `
        -Wait -PassThru
    if ($upgradeProc.ExitCode -ne 0) {
        throw "Silent upgrade while windshare_shell.dll was locked failed with exit code $($upgradeProc.ExitCode)"
    }
    if ((Get-UserPathMatchCount $installDir) -ne 1) {
        throw "Locked-DLL upgrade with addtopath did not add $installDir to user PATH"
    }
    $managedRecord = Get-ManagedUserPathRecord $uninstallRegKey
    if ($managedRecord -ine $installDir) {
        throw "WindShareManagedPathDir after locked-DLL upgrade = '$managedRecord', expected '$installDir'"
    }
    if (-not (Test-Path -LiteralPath $shellDll -PathType Leaf)) {
        throw "Replacement windshare_shell.dll missing after locked-DLL upgrade"
    }
    $renamedOld = @(Get-ChildItem -LiteralPath $installDir -Filter 'windshare_shell.dll.*.old')
    if ($renamedOld.Count -lt 1) {
        throw "Expected NTFS rename-aside .old file during locked-DLL upgrade"
    }
    Stop-LockHelper $dllLockHelper
    $dllLockHelper = $null

    # Verify silent uninstall refuses cleanly without destroying files or registry when
    # either windshare.exe or the bundled wind.exe CLI is running.
    $uninstaller = Join-Path $installDir 'unins000.exe'
    foreach ($guardTarget in @(
        @{ Name = 'windshare.exe'; Path = $windshareExe; Ready = 'exe-lock.ready' },
        @{ Name = 'wind.exe'; Path = $windExe; Ready = 'wind-lock.ready' }
    )) {
        Write-Output "event=desktop_smoke_running_app_uninstall_guard_start binary=$($guardTarget.Name)"
        $exeLockHelper = Start-LockHelper -Mode 'file' -TargetPath $guardTarget.Path -ReadyFile (Join-Path $smokeRoot $guardTarget.Ready)
        $blockedUninstall = Start-Process -FilePath $uninstaller `
            -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') `
            -Wait -PassThru
        if ($blockedUninstall.ExitCode -eq 0) {
            throw "Silent uninstall unexpectedly succeeded while $($guardTarget.Name) was in use"
        }
        if (-not (Test-Path -LiteralPath $windshareExe -PathType Leaf)) {
            throw "Aborted uninstall deleted windshare.exe while $($guardTarget.Name) was in use"
        }
        if (-not (Test-Path -LiteralPath $uninstallRegKey)) {
            throw "Aborted uninstall removed uninstall registry entry while $($guardTarget.Name) was in use"
        }
        if ((Get-UserPathMatchCount $installDir) -ne 1) {
            throw "Aborted uninstall modified user PATH while $($guardTarget.Name) was in use"
        }
        Stop-LockHelper $exeLockHelper
        $exeLockHelper = $null
    }

    # Verify non-admin silent uninstall cleanly removes {app} even while Explorer still maps windshare_shell.dll.
    Write-Output 'event=desktop_smoke_locked_dll_uninstall_start'
    $dllLockHelper = Start-LockHelper -Mode 'dll' -TargetPath $shellDll -ReadyFile (Join-Path $smokeRoot 'dll-lock-uninstall.ready')
    $envEventsBeforeUninstall = Get-EnvBroadcastSnapshotCount $envBroadcastListener
    $uninstallProc = Start-Process -FilePath $uninstaller `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') `
        -Wait -PassThru
    if ($uninstallProc.ExitCode -ne 0) {
        throw "Silent uninstall while windshare_shell.dll was locked failed with exit code $($uninstallProc.ExitCode)"
    }
    $installed = $false

    # Inno Setup's uninstaller copies itself to %TEMP% and finishes cleanup asynchronously after exit.
    Wait-Until { -not (Test-Path -LiteralPath $windshareExe) } 30 'windshare.exe removal'
    Wait-Until { -not (Test-Path -LiteralPath $installDir) } 30 'install directory removal'
    if (@(Get-ChildItem -LiteralPath $smokeRoot -Filter 'windshare-shell-stale*.old' -ErrorAction SilentlyContinue).Count -ne 0) {
        throw "Uninstall unexpectedly wrote stale shell DLL into install parent directory: $smokeRoot"
    }
    Wait-Until { -not (Test-Path -LiteralPath $uninstallRegKey) } 30 'uninstall registry cleanup'
    Wait-Until { (Get-UserPathMatchCount $installDir) -eq 0 } 15 'installer-managed user PATH cleanup'
    Wait-EnvBroadcastWithPathState -Listener $envBroadcastListener -StartIndex $envEventsBeforeUninstall -Dir $installDir -ExpectedPresent $false -Label 'WM_SETTINGCHANGE("Environment") after uninstalling managed PATH'
    if ($RegistrationMode -ceq 'classic') {
        foreach ($regKey in @($clsidKey, $allFsVerbKey)) {
            Wait-Until { -not (Test-Path -LiteralPath $regKey) } 15 "registry cleanup ($regKey)"
        }
    }
    Stop-LockHelper $dllLockHelper
    $dllLockHelper = $null

    # Verify uninstalling after an in-place upgrade of a pre-existing CLI directory prunes the
    # dangling user PATH entry once {app} is completely removed (no zombie PATH).
    Write-Output 'event=desktop_smoke_dangling_path_prune_start'
    New-Item -ItemType Directory -Path $upgradedCliDir -Force | Out-Null
    Set-Content -LiteralPath (Join-Path $upgradedCliDir 'wind.exe') -Value 'prior-standalone-cli' -Encoding ascii
    Add-SmokeUserPathEntry $upgradedCliDir
    $activeInstallDir = $upgradedCliDir
    $danglingInstall = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$upgradedCliDir`"", '/TASKS=addtopath') `
        -Wait -PassThru
    if ($danglingInstall.ExitCode -ne 0) {
        throw "Silent install over pre-existing CLI dir failed with exit code $($danglingInstall.ExitCode)"
    }
    $installed = $true
    if (-not [string]::IsNullOrEmpty((Get-ManagedUserPathRecord $uninstallRegKey))) {
        throw "Pre-existing CLI dir PATH entry was unexpectedly marked installer-managed"
    }
    $envEventsBeforeDanglingUninstall = Get-EnvBroadcastSnapshotCount $envBroadcastListener
    $danglingUninstall = Start-Process -FilePath (Join-Path $upgradedCliDir 'unins000.exe') `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') `
        -Wait -PassThru
    if ($danglingUninstall.ExitCode -ne 0) {
        throw "Silent uninstall of upgraded CLI dir failed with exit code $($danglingUninstall.ExitCode)"
    }
    $installed = $false
    Wait-Until { -not (Test-Path -LiteralPath $upgradedCliDir) } 30 'upgraded CLI directory removal'
    Wait-Until { (Get-UserPathMatchCount $upgradedCliDir) -eq 0 } 15 'dangling user PATH pruning'
    Wait-EnvBroadcastWithPathState -Listener $envBroadcastListener -StartIndex $envEventsBeforeDanglingUninstall -Dir $upgradedCliDir -ExpectedPresent $false -Label 'WM_SETTINGCHANGE("Environment") after pruning dangling PATH'

    # Verify uninstalling from a shared pre-existing PATH directory that still holds unrelated
    # user files preserves both the directory and its pre-existing user PATH entry.
    Write-Output 'event=desktop_smoke_shared_dir_path_preserve_start'
    New-Item -ItemType Directory -Path $sharedPathDir -Force | Out-Null
    $unrelatedTool = Join-Path $sharedPathDir 'keep-me.txt'
    Set-Content -LiteralPath $unrelatedTool -Value 'unrelated user file' -Encoding ascii
    Add-SmokeUserPathEntry $sharedPathDir
    $activeInstallDir = $sharedPathDir
    $sharedInstall = Start-Process -FilePath $installerPath `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/DIR=`"$sharedPathDir`"", '/TASKS=addtopath') `
        -Wait -PassThru
    if ($sharedInstall.ExitCode -ne 0) {
        throw "Silent install into shared PATH dir failed with exit code $($sharedInstall.ExitCode)"
    }
    $installed = $true
    $sharedUninstallLog = Join-Path $smokeRoot 'shared-uninstall.log'
    $sharedUninstall = Start-Process -FilePath (Join-Path $sharedPathDir 'unins000.exe') `
        -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/LOG=`"$sharedUninstallLog`"") `
        -Wait -PassThru
    if ($sharedUninstall.ExitCode -ne 0) {
        throw "Silent uninstall from shared PATH dir failed with exit code $($sharedUninstall.ExitCode)"
    }
    $installed = $false
    # Wait for Inno Setup's temp uninstaller to finish usPostUninstall and close its log before
    # asserting that the pre-existing user PATH entry was preserved.
    Wait-Until {
        (Test-Path -LiteralPath $sharedUninstallLog -PathType Leaf) -and
        ((Get-Content -LiteralPath $sharedUninstallLog -Raw -ErrorAction SilentlyContinue) -match 'Log closed\.')
    } 30 'shared dir uninstall completion'
    Wait-Until { -not (Test-Path -LiteralPath (Join-Path $sharedPathDir 'windshare.exe')) } 30 'shared dir windshare.exe removal'
    Wait-Until { -not (Test-Path -LiteralPath (Join-Path $sharedPathDir 'wind.exe')) } 30 'shared dir wind.exe removal'
    Wait-Until { -not (Test-Path -LiteralPath $uninstallRegKey) } 30 'shared dir uninstall registry cleanup'
    if (-not (Test-Path -LiteralPath $unrelatedTool -PathType Leaf)) {
        throw "Uninstall unexpectedly deleted unrelated file in shared dir: $unrelatedTool"
    }
    if ((Get-UserPathMatchCount $sharedPathDir) -ne 1) {
        throw "Uninstall unexpectedly removed pre-existing user PATH entry for non-empty shared dir: $sharedPathDir"
    }
    $sharedUninstallLogText = Get-Content -LiteralPath $sharedUninstallLog -Raw
    if ($sharedUninstallLogText -match 'Broadcast WM_SETTINGCHANGE') {
        throw 'Uninstall unexpectedly broadcast WM_SETTINGCHANGE when user PATH was unchanged'
    }
    Remove-SmokeUserPathEntry -Dir $sharedPathDir -DeleteIfEmpty (-not $hadPreExistingUserPathValue)

    Write-Output "event=desktop_smoke_passed channel=$Channel version=$Version arch=$Arch mode=$RegistrationMode"
} finally {
    Stop-EnvBroadcastListener $envBroadcastListener
    Stop-LockHelper $exeLockHelper
    Stop-LockHelper $dllLockHelper
    if ($installed) {
        $uninstaller = Join-Path $activeInstallDir 'unins000.exe'
        if (Test-Path -LiteralPath $uninstaller -PathType Leaf) {
            try {
                Start-Process -FilePath $uninstaller -ArgumentList @('/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART') -Wait | Out-Null
            } catch {
                Write-Warning "Best-effort smoke uninstall failed: $($_.Exception.Message)"
            }
        }
    }
    foreach ($pathDir in @($installDir, $upgradedCliDir, $sharedPathDir)) {
        Remove-SmokeUserPathEntry -Dir $pathDir -DeleteIfEmpty (-not $hadPreExistingUserPathValue)
    }
    $tempStaleAfter = @(foreach ($dir in $tempStaleDirs) {
        Get-ChildItem -LiteralPath $dir -Filter 'windshare-shell-stale*.old' -ErrorAction SilentlyContinue | Select-Object -ExpandProperty FullName
    })
    foreach ($stale in $tempStaleAfter) {
        if ($stale -notin $tempStaleBefore) {
            Remove-Item -LiteralPath $stale -Force -ErrorAction SilentlyContinue
        }
    }
    if (Test-Path -LiteralPath $smokeRoot) {
        Start-Sleep -Milliseconds 500
        Remove-Item -LiteralPath $smokeRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}
