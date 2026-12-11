import { chmod, copyFile, mkdir, rm, writeFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import {
  appInfoPlist,
  infoPlistStrings,
  servicesMenuStrings,
  shareExtensionEntitlements,
  shareExtensionInfoPlist,
} from './entries.mjs';

const macosDir = dirname(fileURLToPath(import.meta.url));
const shareExtensionSourceDir = join(macosDir, 'share-extension');
const LOCALES = ['en', 'zh-Hans'];

function runTool(command, args, label) {
  const result = spawnSync(command, args, { stdio: 'inherit' });
  if (result.error) throw result.error;
  if (result.status !== 0) {
    throw new Error(`${label} failed with status ${result.status ?? result.signal}`);
  }
}

export async function buildMacosAppBundle({
  staging,
  desktopDir,
  cargo,
  profile,
  executable,
  hostLibrary,
  id,
  signIdentity = process.env.WINDSHARE_MACOS_SIGN_IDENTITY ?? '-',
}) {
  const appDir = join(staging, id.appName);
  const contentsDir = join(appDir, 'Contents');
  const macosBinDir = join(contentsDir, 'MacOS');
  const frameworksDir = join(contentsDir, 'Frameworks');
  const resourcesDir = join(contentsDir, 'Resources');
  const pluginsDir = join(contentsDir, 'PlugIns');
  const appexDir = join(pluginsDir, id.shareExtensionBundleName);
  const appexContentsDir = join(appexDir, 'Contents');
  const appexMacosDir = join(appexContentsDir, 'MacOS');
  const appexResourcesDir = join(appexContentsDir, 'Resources');

  await Promise.all([
    mkdir(macosBinDir, { recursive: true }),
    mkdir(frameworksDir, { recursive: true }),
    mkdir(resourcesDir, { recursive: true }),
    mkdir(appexMacosDir, { recursive: true }),
    mkdir(appexResourcesDir, { recursive: true }),
  ]);

  const bundledExecutable = join(macosBinDir, 'windshare');
  const bundledLibrary = join(frameworksDir, 'libwindshare_host.dylib');
  await copyFile(executable, bundledExecutable);
  await chmod(bundledExecutable, 0o755);
  await copyFile(hostLibrary, bundledLibrary);
  await chmod(bundledLibrary, 0o755);

  runTool(
    'install_name_tool',
    ['-id', '@executable_path/../Frameworks/libwindshare_host.dylib', bundledLibrary],
    'install_name_tool',
  );

  const iconsetDir = join(staging, 'WindShare.iconset');
  runTool(
    cargo[0],
    [
      ...cargo.slice(1),
      'run',
      '--manifest-path',
      join(desktopDir, 'Cargo.toml'),
      '--locked',
      '-p',
      'windshare-shell',
      '--example',
      'package_assets',
      '--',
      '--macos',
      iconsetDir,
    ],
    'macOS iconset rendering',
  );
  runTool(
    'iconutil',
    ['-c', 'icns', iconsetDir, '-o', join(resourcesDir, id.iconFile)],
    'iconutil',
  );
  await rm(iconsetDir, { recursive: true, force: true });

  const appPlistPath = join(contentsDir, 'Info.plist');
  await writeFile(appPlistPath, appInfoPlist(id));
  await writeFile(join(contentsDir, 'PkgInfo'), 'APPL????');

  const plistFilesToLint = [appPlistPath];
  for (const locale of LOCALES) {
    const lprojDir = join(resourcesDir, `${locale}.lproj`);
    await mkdir(lprojDir, { recursive: true });
    const infoStringsPath = join(lprojDir, 'InfoPlist.strings');
    const servicesStringsPath = join(lprojDir, 'ServicesMenu.strings');
    await writeFile(infoStringsPath, infoPlistStrings(id, locale));
    await writeFile(servicesStringsPath, servicesMenuStrings(id, locale));
    plistFilesToLint.push(infoStringsPath, servicesStringsPath);
  }

  const appexPlistPath = join(appexContentsDir, 'Info.plist');
  await writeFile(appexPlistPath, shareExtensionInfoPlist(id));
  plistFilesToLint.push(appexPlistPath);

  for (const locale of LOCALES) {
    const lprojDir = join(appexResourcesDir, `${locale}.lproj`);
    await mkdir(lprojDir, { recursive: true });
    const infoStringsPath = join(lprojDir, 'InfoPlist.strings');
    await writeFile(infoStringsPath, infoPlistStrings(id, locale));
    plistFilesToLint.push(infoStringsPath);
  }

  const appexBinary = join(appexMacosDir, id.shareExtensionName);
  runTool(
    'xcrun',
    [
      '-sdk',
      'macosx',
      'swiftc',
      profile === 'release' ? '-O' : '-Onone',
      '-parse-as-library',
      '-module-name',
      id.shareExtensionName,
      '-target',
      id.swiftTarget,
      '-framework',
      'AppKit',
      '-framework',
      'Foundation',
      '-framework',
      'UniformTypeIdentifiers',
      '-Xlinker',
      '-e',
      '-Xlinker',
      '_NSExtensionMain',
      join(shareExtensionSourceDir, 'SelectionResolver.swift'),
      join(shareExtensionSourceDir, 'ShareViewController.swift'),
      '-o',
      appexBinary,
    ],
    'Share Extension swiftc build',
  );
  await chmod(appexBinary, 0o755);

  const entitlementsPath = join(staging, 'ShareExtension.entitlements');
  await writeFile(entitlementsPath, shareExtensionEntitlements());
  plistFilesToLint.push(entitlementsPath);

  for (const plistFile of plistFilesToLint) {
    runTool('plutil', ['-lint', '-s', plistFile], `plutil lint (${plistFile})`);
  }

  const isAdHoc = signIdentity === '-';
  const signBase = ['--force', '--sign', signIdentity, ...(isAdHoc ? [] : ['--options', 'runtime', '--timestamp'])];
  // Sign inside-out per Apple bundle sealing rules: embedded dylib -> appex -> outer app.
  runTool('codesign', [...signBase, bundledLibrary], 'codesign host dylib');
  runTool(
    'codesign',
    [...signBase, '--entitlements', entitlementsPath, appexDir],
    'codesign Share Extension',
  );
  runTool('codesign', [...signBase, appDir], 'codesign WindShare.app');
  runTool(
    'codesign',
    ['--verify', '--deep', '--strict', '--verbose=4', appDir],
    'codesign strict verification',
  );

  await rm(entitlementsPath, { force: true });

  return {
    appDir,
    appexDir,
    executablePath: bundledExecutable,
    libraryPath: bundledLibrary,
  };
}
