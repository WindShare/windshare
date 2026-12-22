[Messages]
english.WizardSelectTasks=Install {#DesktopName}
english.SelectTasksDesc=Installation options
chinesesimplified.WizardSelectTasks=安装 {#DesktopName}
chinesesimplified.SelectTasksDesc=安装选项

[CustomMessages]
english.AddFirewallRules=Add missing firewall rules for WindShare{#ChannelSuffix} direct connections (all networks, admin required)
chinesesimplified.AddFirewallRules=添加缺失的防火墙规则，帮助 WindShare{#ChannelSuffix} 直连（所有网络，需管理员权限）
english.FirewallPreservedBlock=Setup kept existing Windows Firewall rules that block inbound traffic for WindShare{#ChannelSuffix}. Some direct connections may be limited.
chinesesimplified.FirewallPreservedBlock=已保留 Windows 防火墙中针对 WindShare{#ChannelSuffix} 的入站阻止规则，部分直连可能受限。
english.FirewallWarning=Windows Firewall setup failed. You can still use WindShare. To retry, run Setup again and select the firewall option.
chinesesimplified.FirewallWarning=防火墙设置失败，仍可使用 WindShare。若要重试，请重新运行安装程序并勾选防火墙选项。
english.FirewallUnknown=Setup couldn't confirm which rules were added. You can still use WindShare. Check Windows Firewall or run Setup again to add missing rules.
chinesesimplified.FirewallUnknown=无法确认已添加哪些防火墙规则，仍可使用 WindShare。可在 Windows 防火墙中查看，或重新运行安装程序并勾选防火墙选项。
english.FirewallPartial=Only some firewall rules were added. You can still use WindShare. To retry, run Setup again and select the firewall option.
chinesesimplified.FirewallPartial=仅添加了部分防火墙规则，仍可使用 WindShare。若要重试，请重新运行安装程序并勾选防火墙选项。
english.RemoveFirewallRules=Remove the firewall rules for this installation of {#DesktopName}? This requires administrator permission.
chinesesimplified.RemoveFirewallRules=同时移除为当前安装的 {#DesktopName} 添加的防火墙规则吗？此操作需要管理员权限。
english.FirewallRemovalWarning=Some firewall rules may remain. You can remove them in Windows Firewall. Uninstallation will continue.
chinesesimplified.FirewallRemovalWarning=部分规则可能仍然保留，可在 Windows 防火墙中手动移除。卸载将继续。
english.ExplorerMenu=Add “Share with WindShare{#ChannelSuffix}” to the File Explorer context menu
chinesesimplified.ExplorerMenu=在资源管理器右键菜单中添加“用 WindShare 分享{#ChannelSuffix}”
english.ExplorerAndShare=Add {#DesktopName} to the File Explorer context menu and Windows Share
chinesesimplified.ExplorerAndShare=将 {#DesktopName} 添加到资源管理器右键菜单和 Windows 共享面板
english.ClassicHint=On Windows 11, right-click a file or folder and select “Show more options” → “Share with WindShare{#ChannelSuffix}”.
chinesesimplified.ClassicHint=在 Windows 11 中，右键点击文件或文件夹，选择“显示更多选项” → “用 WindShare 分享{#ChannelSuffix}”。
#ifdef SparsePackage
english.IntegrationUnavailable=Adding File Explorer and Windows Share commands requires Windows 11. You can drag files into {#DesktopName} to share them.
chinesesimplified.IntegrationUnavailable=添加右键分享和 Windows 共享入口需要 Windows 11。可将文件拖入 {#DesktopName} 分享。
#else
english.IntegrationUnavailable=This installer can’t add a right-click command on Arm64. You can drag files into {#DesktopName} to share them.
chinesesimplified.IntegrationUnavailable=此安装包无法在 ARM64 设备上添加右键分享入口。可将文件拖入 {#DesktopName} 分享。
#endif
english.Location=Install in
chinesesimplified.Location=安装位置
english.ChangeFolder=&Location…
chinesesimplified.ChangeFolder=更改位置(&L)…
english.FolderConflict=Choose an empty folder for WindShare, or create a new subfolder in %1.
chinesesimplified.FolderConflict=请选择一个空文件夹，或在 %1 中新建一个子文件夹来安装 WindShare。
english.PreservedVersions=Some files in %1 couldn’t be verified and were kept. To reinstall after uninstalling, choose an empty folder or move the remaining files to a backup location first.
chinesesimplified.PreservedVersions=已保留 %1 中无法确认归属的文件。卸载后如需重装，请选择空文件夹，或先将残留文件移至备份位置。
english.KeepLocation={#DesktopName} is installed in %1. To change its location, uninstall it first.
chinesesimplified.KeepLocation={#DesktopName} 已安装在 %1。如需更改位置，请先卸载。
english.MaintenanceBusy=Another installation or removal of {#DesktopName} is in progress. Try again when it finishes.
chinesesimplified.MaintenanceBusy=正在安装或卸载 {#DesktopName}。请等待操作完成后重试。
english.MaintenanceUnavailable=Windows couldn’t start maintenance for {#DesktopName}. Close any other installers and try again.
chinesesimplified.MaintenanceUnavailable=Windows 无法开始安装或卸载 {#DesktopName}。请关闭其他安装程序后重试。
english.CloseToInstall={#DesktopName} is running. Wait for active shares to finish, then close {#DesktopName} and retry installation.
chinesesimplified.CloseToInstall={#DesktopName} 正在运行。请等待分享结束，退出 {#DesktopName} 后重试安装。
english.CloseToRemove={#DesktopName} is running. Wait for active shares to finish, then close {#DesktopName} and retry uninstallation.
chinesesimplified.CloseToRemove={#DesktopName} 正在运行。请等待分享结束，退出 {#DesktopName} 后重试卸载。
english.DesktopOccupied={#DesktopName} was installed. Setup couldn’t create a desktop shortcut because the name is already in use. Open {#DesktopName} from the Start menu.
chinesesimplified.DesktopOccupied={#DesktopName} 已安装。桌面上已有同名项目，未创建快捷方式。可从开始菜单启动 {#DesktopName}。
english.ShortcutFailed=WindShare was installed, but some shortcuts could not be updated. Open %1 to start WindShare.
chinesesimplified.ShortcutFailed=WindShare 已安装，但部分快捷方式未能更新。可打开 %1 启动 WindShare。
english.LocationMissing=The installation folder %1 is unavailable. Reconnect the drive or choose a new location if the original is permanently lost.
chinesesimplified.LocationMissing=无法访问安装目录 %1。请重新连接原磁盘。如果原目录已永久丢失，请更改安装位置。
english.ConfirmReinstall=The installation folder %1 is missing. Recreate it and reinstall {#DesktopName} there?
chinesesimplified.ConfirmReinstall=原安装目录 %1 已不存在。要重新创建该目录并在此安装 {#DesktopName} 吗？
english.ConfirmRetry=Reinstallation at %1 was interrupted. Retry in the same folder?
chinesesimplified.ConfirmRetry=上次在 %1 的重装已中断。要在此目录重试吗？
english.RebuildBlocked=Setup can’t safely retry in %1. Choose a new empty folder to leave the original files untouched.
chinesesimplified.RebuildBlocked=无法在 %1 中安全地重试安装。请选择其他空文件夹，原目录中的文件会保留。
english.RebuildUnavailable=Windows couldn’t read the details of %1. Check that you can access the folder and run Setup again.
chinesesimplified.RebuildUnavailable=Windows 无法读取 %1 的目录信息。请确认可以访问此目录后重新运行安装程序。
english.RebuildMismatch=Setup couldn’t confirm that %1 is the folder it just created. Check the folder before retrying. If it’s empty and unused, move it aside and run Setup again.
chinesesimplified.RebuildMismatch=无法确认 %1 是安装程序刚创建的目录。请先检查此目录。如果目录为空且未被使用，请将其移至其他位置后重新运行安装程序。
english.RecoveryDeclined=Go back to choose a different folder or cancel Setup.
chinesesimplified.RecoveryDeclined=请返回选择其他安装位置，或取消安装。
english.ConfirmReplacement=Replace the unavailable installation at %1? Windows will use the new location. Files at the original location will be left untouched.
chinesesimplified.ConfirmReplacement=要替换无法访问的 %1 中的安装吗？Windows 将使用新位置。原目录中的文件不会被删除。
#ifdef SparsePackage
english.RegistrationWarning=File Explorer and Windows Share commands are unavailable. Run Setup again to retry.
chinesesimplified.RegistrationWarning=右键分享和 Windows 共享入口暂不可用。可重新运行安装程序修复。
#else
english.RegistrationWarning=Right-click sharing is unavailable. Run Setup again to retry.
chinesesimplified.RegistrationWarning=右键分享暂不可用。可重新运行安装程序修复。
#endif
english.RemovalWarning=Windows couldn’t finish removing the sharing commands. Run Setup again to retry.
chinesesimplified.RemovalWarning=未能完成分享入口的移除。可重新运行安装程序重试。
english.RestoredWarning=Your previous sharing commands are still available. Run Setup again to retry the update.
chinesesimplified.RestoredWarning=已保留原有分享入口。可重新运行安装程序重试更新。
english.RecoveryWarning=Windows sharing commands may be unavailable. Run Setup again to repair them.
chinesesimplified.RecoveryWarning=系统分享入口可能不可用。可重新运行安装程序修复。
english.CannotRemoveState=Close WindShare, check write access to the installation folder and try uninstalling again. Run Setup to restore sharing commands if you keep the app.
chinesesimplified.CannotRemoveState=请退出 WindShare，检查安装目录的写入权限后重试卸载。如需继续使用，请重新运行安装程序恢复分享入口。
english.CannotUnregister=Windows could not remove the WindShare sharing commands. Close WindShare and try again.
chinesesimplified.CannotUnregister=Windows 未能移除 WindShare 分享入口。请退出 WindShare 后重试。
english.RemoveAnyway=Choose Retry to try again or Abort to cancel. Ignore continues uninstalling and may leave sharing commands behind.
chinesesimplified.RemoveAnyway=选择“重试”以再次尝试，或选择“中止”取消卸载。选择“忽略”将继续卸载，分享入口可能会保留。
english.Downgrade=A newer version of WindShare is already installed. Use the latest installer.
chinesesimplified.Downgrade=已安装更高版本的 WindShare，请使用最新的安装包。
english.VersionUnknown=Windows could not verify the installed version. To replace it anyway, run Setup with /ALLOWDOWNGRADE=1.
chinesesimplified.VersionUnknown=无法确认已安装的版本。如需强制替换，请使用 /ALLOWDOWNGRADE=1 运行安装程序。
english.UnverifiedFolder=Could not verify the WindShare installation in %1. Restore the original folder and try again. If the installation is lost, move the old WindShare folder to a backup location, then run Setup and choose a new folder.
chinesesimplified.UnverifiedFolder=无法确认 %1 中的 WindShare 安装。请恢复原安装目录后重试。如果原安装已丢失，请将旧的 WindShare 目录移至备份位置，再运行安装程序并选择新目录。
english.InstallRecordError=Could not confirm the WindShare installation folder. Check that the original folder and its files are accessible, then retry.
chinesesimplified.InstallRecordError=无法确认 WindShare 安装目录。请检查原安装目录及其中的文件是否可以访问，然后重试。
english.IncompleteInstall={#DesktopName} (incomplete installation)
chinesesimplified.IncompleteInstall={#DesktopName}（安装未完成）
english.PrepareFailed=Could not prepare the new WindShare folder. Check free space and folder permissions, then retry.
chinesesimplified.PrepareFailed=无法创建 WindShare 的新版本目录。请检查磁盘空间和目录写入权限后重试。
english.VerifyFailed=The new WindShare files could not be verified. Download the installer again and retry.
chinesesimplified.VerifyFailed=无法验证新版本文件。请重新下载安装包后重试。
english.PublishFailed=Could not switch to the new WindShare version. Check that the installation folder is writable and run Setup again.
chinesesimplified.PublishFailed=无法切换到新版本。请确认安装目录可写，然后重新运行安装程序。
english.PreviousUnchanged=The previous version is still selected.
chinesesimplified.PreviousUnchanged=仍保留原版本。
english.PreviousRestored=The previous launcher has been restored.
chinesesimplified.PreviousRestored=已恢复原版本的启动程序。
english.LauncherRecoveryFailed=The previous launcher could not be restored. WindShare may not start until repaired.
chinesesimplified.LauncherRecoveryFailed=无法恢复原版本的启动程序，修复前 WindShare 可能无法启动。
english.ShellRecoveryFailed=The previous sharing settings could not be restored. Sharing commands may be unavailable until repaired.
chinesesimplified.ShellRecoveryFailed=无法恢复原版本的分享入口设置，修复前分享入口可能不可用。
english.RecoveryFailed=The previous installation could not be restored. WindShare may not work until repaired.
chinesesimplified.RecoveryFailed=无法恢复原有安装，修复前 WindShare 可能无法正常工作。
