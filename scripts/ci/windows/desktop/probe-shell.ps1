param(
    [Parameter(Mandatory)][ValidateSet('release', 'development')][string]$Channel,
    [Parameter(Mandatory)][string]$ExpectedIcon,
    [Parameter(Mandatory)][string]$ExpectedClsid,
    [Parameter(Mandatory)][string]$FixtureDir
)
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @"
using System;
using System.Collections.Generic;
using System.IO;
using System.Runtime.InteropServices;
using System.Text;

[ComImport, Guid("a08ce4d0-fa25-44ab-b57c-c7b1c323e0b9"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
public interface IExplorerCommandProbe {
    [PreserveSig] int GetTitle(IntPtr psiItemArray, [MarshalAs(UnmanagedType.LPWStr)] out string ppszName);
    [PreserveSig] int GetIcon(IntPtr psiItemArray, [MarshalAs(UnmanagedType.LPWStr)] out string ppszIcon);
    [PreserveSig] int GetToolTip(IntPtr psiItemArray, [MarshalAs(UnmanagedType.LPWStr)] out string ppszInfotip);
    [PreserveSig] int GetCanonicalName(out Guid pguidCommandName);
    [PreserveSig] int GetState(IntPtr psiItemArray, bool fOkToBeSlow, out uint pCmdState);
    [PreserveSig] int Invoke(IntPtr psiItemArray, IntPtr pbc);
    [PreserveSig] int GetFlags(out uint pFlags);
    [PreserveSig] int EnumSubCommands(out IntPtr ppEnum);
}

[ComImport, Guid("000214E6-0000-0000-C000-000000000046"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
public interface IShellFolderProbe {
    [PreserveSig] int ParseDisplayName(IntPtr hwnd, IntPtr pbc, [MarshalAs(UnmanagedType.LPWStr)] string pszDisplayName, out uint pchEaten, out IntPtr ppidl, ref uint pdwAttributes);
    [PreserveSig] int EnumObjects(IntPtr hwnd, uint grfFlags, out IntPtr ppenumIDList);
    [PreserveSig] int BindToObject(IntPtr pidl, IntPtr pbc, ref Guid riid, out IntPtr ppv);
    [PreserveSig] int BindToStorage(IntPtr pidl, IntPtr pbc, ref Guid riid, out IntPtr ppv);
    [PreserveSig] int CompareIDs(IntPtr lParam, IntPtr pidl1, IntPtr pidl2);
    [PreserveSig] int CreateViewObject(IntPtr hwndOwner, ref Guid riid, out IntPtr ppv);
    [PreserveSig] int GetAttributesOf(uint cidl, [MarshalAs(UnmanagedType.LPArray)] IntPtr[] apidl, ref uint rgfInOut);
    [PreserveSig] int GetUIObjectOf(IntPtr hwndOwner, uint cidl, [MarshalAs(UnmanagedType.LPArray)] IntPtr[] apidl, ref Guid riid, IntPtr rgfReserved, out IntPtr ppv);
    [PreserveSig] int GetDisplayNameOf(IntPtr pidl, uint uFlags, IntPtr pName);
    [PreserveSig] int SetNameOf(IntPtr hwnd, IntPtr pidl, [MarshalAs(UnmanagedType.LPWStr)] string pszName, uint uFlags, out IntPtr ppidlOut);
}

[ComImport, Guid("000214E4-0000-0000-C000-000000000046"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
public interface IContextMenuProbe {
    [PreserveSig] int QueryContextMenu(IntPtr hmenu, uint indexMenu, uint idCmdFirst, uint idCmdLast, uint uFlags);
    [PreserveSig] int InvokeCommand(IntPtr pici);
    [PreserveSig] int GetCommandString(UIntPtr idCmd, uint uType, IntPtr pReserved, IntPtr pszName, uint cchMax);
}

public static class WindShareShellProbe {
    [DllImport("shell32.dll", CharSet = CharSet.Unicode)]
    static extern int SHParseDisplayName(string pszName, IntPtr pbc, out IntPtr ppidl, uint sfgaoIn, out uint psfgaoOut);

    [DllImport("shell32.dll")]
    static extern int SHBindToParent(IntPtr pidl, ref Guid riid, out IntPtr ppv, out IntPtr ppidlLast);

    [DllImport("shell32.dll")]
    static extern int SHCreateShellItemArrayFromIDLists(uint count,
        [In, MarshalAs(UnmanagedType.LPArray, SizeParamIndex = 0)] IntPtr[] pidls, out IntPtr items);

    [DllImport("user32.dll")]
    public static extern IntPtr GetShellWindow();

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

    public static string[] InspectCom(string clsidText, IntPtr selection) {
        Type comType = Type.GetTypeFromCLSID(new Guid(clsidText), true);
        object instance = Activator.CreateInstance(comType);
        try {
            var cmd = (IExplorerCommandProbe)instance;
            string title;
            int hrTitle = cmd.GetTitle(selection, out title);
            if (hrTitle != 0) throw new COMException("GetTitle failed", hrTitle);
            string icon;
            int hrIcon = cmd.GetIcon(selection, out icon);
            if (hrIcon != 0) throw new COMException("GetIcon failed", hrIcon);
            Guid canonical;
            int hrGuid = cmd.GetCanonicalName(out canonical);
            if (hrGuid != 0) throw new COMException("GetCanonicalName failed", hrGuid);
            uint state;
            int hrState = cmd.GetState(selection, true, out state);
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

    public static string[] QueryShellMenuLabels(string parentDir, string[] childNames, string clsid, string title) {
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
            // The Shell can filter per-user verbs when the caller isn't the user's Explorer.
            // Exercise the registered command on the actual selection even in that host.
            int hrItems = SHCreateShellItemArrayFromIDLists((uint)fullPidls.Count, fullPidls.ToArray(), out var items);
            if (hrItems != 0) throw new COMException("SHCreateShellItemArrayFromIDLists failed", hrItems);
            try {
                var command = InspectCom(clsid, items);
                const string enabled = "0"; // ECS_ENABLED
                if (command[0] != title || command[3] != enabled) {
                    throw new InvalidOperationException(
                        $"Expected enabled '{title}' for {fullPidls.Count} items, got '{command[0]}' state={command[3]}");
                }
            } finally {
                Marshal.Release(items);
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

# Resolve from the merged class registration just as a client would. Checking the
# CLSID alone would also pass with a missing, duplicated or single-select verb.
$verbs = @(Get-ChildItem -LiteralPath 'Registry::HKEY_CLASSES_ROOT\AllFilesystemObjects\shell' |
    Where-Object { $_.GetValue('ExplorerCommandHandler') -ieq $ExpectedClsid })
if ($verbs.Count -ne 1 -or $verbs[0].GetValue('MultiSelectModel') -cne 'Player') {
    throw "Expected one multi-select shell verb for $ExpectedClsid, found $($verbs.Count)"
}
foreach ($restriction in 'LegacyDisable', 'ProgrammaticAccessOnly', 'Extended', 'AppliesTo') {
    if ($restriction -in $verbs[0].GetValueNames()) {
        throw "Unexpected visibility restriction on $ExpectedClsid verb: $restriction"
    }
}
$handler = $verbs[0].GetValue('ExplorerCommandHandler')
$com = [WindShareShellProbe]::InspectCom($handler, [IntPtr]::Zero)
$title = $com[0]
if ([string]::IsNullOrWhiteSpace($title) -or ($title.EndsWith(' (Dev)') -ne ($Channel -ceq 'development'))) {
    throw "Explorer command does not identify the $Channel channel: $title"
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

# The hosted Windows runner is elevated. Its popup is not the normal user's
# Explorer menu. Keep duplicate detection everywhere and require visibility on
# a regular desktop, where the popup is evidence of the installed experience.
$hasShell = [WindShareShellProbe]::GetShellWindow() -ne [IntPtr]::Zero
$principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
$elevated = $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
function Assert-ShellSelection([string]$Selection, [string[]]$Names) {
    $labels = [WindShareShellProbe]::QueryShellMenuLabels($FixtureDir, $Names, $handler, $title)
    $matchesFound = @($labels -ceq $title).Count
    Write-Output "event=desktop_shell_selection channel=$Channel selection=$Selection enabled=true shell=$hasShell elevated=$elevated menu_matches=$matchesFound"
    if ($matchesFound -gt 1 -or ($hasShell -and -not $elevated -and $matchesFound -ne 1)) {
        throw "Windows Shell $Selection menu must contain one '$title' command (labels: $($labels -join ', '))"
    }
}

Assert-ShellSelection 'mixed' @('sample-01.txt', 'sample-folder')
Assert-ShellSelection 'multi16' @(1..16 | ForEach-Object { "sample-$('{0:D2}' -f $_).txt" })
Write-Output "event=desktop_com_and_shell_probe_passed channel=$Channel title=$title clsid=$($com[2])"
