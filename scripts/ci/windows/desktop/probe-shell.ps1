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

# Verify Windows Shell itself resolves the AllFilesystemObjects verb for mixed file+folder
# selections and >15-item multi-selections (MultiSelectModel=Player).
$mixedLabels = [WindShareShellProbe]::QueryShellMenuLabels($FixtureDir, @('sample-01.txt', 'sample-folder'))
if (@($mixedLabels -ceq $title).Count -ne 1) {
    throw "Windows Shell mixed file+folder menu must contain one '$title' command (labels: $($mixedLabels -join ', '))"
}
$multiNames = @(1..16 | ForEach-Object { "sample-$('{0:D2}' -f $_).txt" })
$multiLabels = [WindShareShellProbe]::QueryShellMenuLabels($FixtureDir, $multiNames)
if (@($multiLabels -ceq $title).Count -ne 1) {
    throw "Windows Shell 16-file multi-selection menu must contain one '$title' command (labels: $($multiLabels -join ', '))"
}
Write-Output "event=desktop_com_and_shell_probe_passed channel=$Channel title=$($com[0]) clsid=$($com[2]) mixed_count=$($mixedLabels.Count) multi16_count=$($multiLabels.Count)"
