import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { writeFile, mkdir } from 'node:fs/promises';
import { join } from 'node:path';

export function windowsChannelIdentity(channel) {
  const isRelease = channel === 'release';
  const clsid = readFileSync(new URL(`./contract/${channel}.clsid`, import.meta.url), 'utf8').trim();
  return {
    name: isRelease ? 'WindShare.Desktop' : 'WindShare.Desktop.Development',
    displayName: isRelease ? 'WindShare' : 'WindShare (Development)',
    applicationId: 'WindShare',
    clsid,
    verbKey: isRelease ? 'WindShare.Share' : 'WindShare.Share.Development',
    innoAppId: isRelease ? '4B8359A6-9125-42F7-B7C5-8E77492E8C0B' : '9A4C1F58-53D4-4A6D-94B0-2D6B8E5B31C2',
    installSubdir: isRelease ? 'WindShare Desktop' : 'WindShare Desktop Dev',
  };
}

// Inno stages links before registration, so Get-AppxPackage could still describe
// the previous publisher. Windows encodes the first 64 hash bits as 13 base32 digits.
export function packagedAppUserModelId({ name, publisher, applicationId }) {
  const alphabet = '0123456789abcdefghjkmnpqrstvwxyz';
  const hash = createHash('sha256').update(publisher, 'utf16le').digest();
  const padded = hash.readBigUInt64BE() << 1n;
  let publisherId = '';
  for (let shift = 60n; shift >= 0n; shift -= 5n) {
    publisherId += alphabet[Number((padded >> shift) & 31n)];
  }
  return `${name}_${publisherId}!${applicationId}`;
}

const xml = value => String(value).replaceAll('&', '&amp;').replaceAll('"', '&quot;').replaceAll('<', '&lt;');

export async function writeWindowsManifests(directory, configuration) {
  const escaped = Object.fromEntries(
    Object.entries(configuration).map(([key, value]) => [key, value === null ? '' : xml(value)]),
  );
  await mkdir(directory, { recursive: true });
  if (configuration.payloadKind !== 'classic') {
    // Inno Setup owns Start Menu shortcuts and full product uninstallation across both modes.
    // AppListEntry="none" suppresses the Sparse Package from the Start Menu All Apps list so it
    // acts as a Windows 11 identity and shell-integration sidecar; Windows Settings Installed
    // apps and package tools (winget, Get-AppxPackage) may still list it depending on OS build.
    await writeFile(join(directory, 'AppxManifest.xml'), `<?xml version="1.0" encoding="utf-8"?>
<Package xmlns="http://schemas.microsoft.com/appx/manifest/foundation/windows10"
 xmlns:uap="http://schemas.microsoft.com/appx/manifest/uap/windows10"
 xmlns:uap10="http://schemas.microsoft.com/appx/manifest/uap/windows10/10"
 xmlns:rescap="http://schemas.microsoft.com/appx/manifest/foundation/windows10/restrictedcapabilities"
 xmlns:com="http://schemas.microsoft.com/appx/manifest/com/windows10"
 xmlns:desktop4="http://schemas.microsoft.com/appx/manifest/desktop/windows10/4"
 xmlns:desktop5="http://schemas.microsoft.com/appx/manifest/desktop/windows10/5"
 IgnorableNamespaces="uap uap10 rescap com desktop4 desktop5">
 <Identity Name="${escaped.name}" Publisher="${escaped.publisher}" Version="${escaped.version}" ProcessorArchitecture="${escaped.architecture}" />
 <Properties>
  <DisplayName>${escaped.displayName}</DisplayName><PublisherDisplayName>WindShare</PublisherDisplayName>
  <Logo>Assets\\logo-50.png</Logo><uap10:AllowExternalContent>true</uap10:AllowExternalContent>
 </Properties>
 <Resources><Resource Language="en-us" /><Resource Language="zh-cn" /></Resources>
 <Dependencies><TargetDeviceFamily Name="Windows.Desktop" MinVersion="10.0.22000.0" MaxVersionTested="10.0.26100.0" /></Dependencies>
 <Applications>
  <Application Id="${escaped.applicationId}" Executable="windshare.exe" uap10:TrustLevel="mediumIL" uap10:RuntimeBehavior="win32App">
   <uap:VisualElements AppListEntry="none" DisplayName="${escaped.displayName}" Description="${escaped.displayName}" BackgroundColor="transparent"
    Square150x150Logo="Assets\\logo-150.png" Square44x44Logo="Assets\\logo-44.png" />
   <Extensions>
    <com:Extension Category="windows.comServer"><com:ComServer><com:SurrogateServer DisplayName="${escaped.displayName}">
     <com:Class Id="${escaped.clsid}" Path="windshare_shell.dll" ThreadingModel="STA" />
    </com:SurrogateServer></com:ComServer></com:Extension>
    <desktop4:Extension Category="windows.fileExplorerContextMenus"><desktop4:FileExplorerContextMenus>
     <desktop5:ItemType Type="*"><desktop5:Verb Id="ShareWithWindShare" Clsid="${escaped.clsid}" /></desktop5:ItemType>
     <desktop5:ItemType Type="Directory"><desktop5:Verb Id="ShareWithWindShare" Clsid="${escaped.clsid}" /></desktop5:ItemType>
    </desktop4:FileExplorerContextMenus></desktop4:Extension>
    <uap:Extension Category="windows.shareTarget"><uap:ShareTarget>
     <uap:SupportedFileTypes><uap:SupportsAnyFileType /></uap:SupportedFileTypes>
     <uap:DataFormat>StorageItems</uap:DataFormat>
    </uap:ShareTarget></uap:Extension>
   </Extensions>
  </Application>
 </Applications>
 <Capabilities><rescap:Capability Name="runFullTrust" /><rescap:Capability Name="unvirtualizedResources" /></Capabilities>
</Package>
`);
  }
  const msixLine = configuration.payloadKind !== 'classic'
    ? ` <msix xmlns="urn:schemas-microsoft-com:msix.v1" publisher="${escaped.publisher}" packageName="${escaped.name}" applicationId="${escaped.applicationId}" />\n`
    : '';
  await writeFile(join(directory, 'windshare.manifest'), `<?xml version="1.0" encoding="utf-8"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
 <assemblyIdentity version="${escaped.version}" name="WindShare.Desktop" type="win32" />
 <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3"><security><requestedPrivileges>
  <requestedExecutionLevel level="asInvoker" uiAccess="false" />
 </requestedPrivileges></security></trustInfo>
 <application xmlns="urn:schemas-microsoft-com:asm.v3"><windowsSettings>
  <dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2</dpiAwareness>
  <longPathAware xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">true</longPathAware>
 </windowsSettings></application>
${msixLine}</assembly>
`);
  // A stale uninstall entry alone cannot claim a directory that has since been repurposed.
  await writeFile(join(directory, 'desktop.id'), configuration.innoAppId, 'ascii');
  await writeFile(join(directory, 'identity.json'), JSON.stringify(configuration, null, 2) + '\n');
}
