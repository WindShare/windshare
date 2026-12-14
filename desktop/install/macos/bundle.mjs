import { chmod, copyFile, mkdir, rm, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { stageLicenses } from '../licenses.mjs';
import {
  appInfoPlist,
  servicesMenuStrings,
} from './entries.mjs';

export const AD_HOC_SIGNING_IDENTITY = '-';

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
  executable,
  hostLibrary,
  id,
  signingIdentity,
}) {
  const appDir = join(staging, id.appName);
  const contentsDir = join(appDir, 'Contents');
  const macosBinDir = join(contentsDir, 'MacOS');
  const frameworksDir = join(contentsDir, 'Frameworks');
  const resourcesDir = join(contentsDir, 'Resources');

  await Promise.all([
    mkdir(macosBinDir, { recursive: true }),
    mkdir(frameworksDir, { recursive: true }),
    mkdir(resourcesDir, { recursive: true }),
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

  // Finder may copy just the app. Seal its own notices with the other resources.
  await stageLicenses(join(resourcesDir, 'Licenses'));

  const appPlistPath = join(contentsDir, 'Info.plist');
  await writeFile(appPlistPath, appInfoPlist(id));
  await writeFile(join(contentsDir, 'PkgInfo'), 'APPL????');

  // Only Services menu labels differ by locale; omitting `InfoPlist.strings` avoids
  // shadowing `Info.plist` bundle names with identical unlocalized strings.
  const plistFilesToLint = [appPlistPath];
  for (const locale of LOCALES) {
    const lprojDir = join(resourcesDir, `${locale}.lproj`);
    await mkdir(lprojDir, { recursive: true });
    const servicesStringsPath = join(lprojDir, 'ServicesMenu.strings');
    await writeFile(servicesStringsPath, servicesMenuStrings(id, locale));
    plistFilesToLint.push(servicesStringsPath);
  }

  for (const plistFile of plistFilesToLint) {
    runTool('plutil', ['-lint', '-s', plistFile], `plutil lint (${plistFile})`);
  }

  const isAdHoc = signingIdentity === AD_HOC_SIGNING_IDENTITY;
  const signBase = ['--force', '--sign', signingIdentity, ...(isAdHoc ? [] : ['--options', 'runtime', '--timestamp'])];
  console.log(JSON.stringify({
    event: 'macos_bundle_signing', bundleId: id.bundleId, version: id.bundleVersion,
    architecture: id.architecture, mode: isAdHoc ? 'ad-hoc' : 'certificate',
  }));
  // Sign inside-out per Apple bundle sealing rules: embedded dylib -> outer app.
  runTool('codesign', [...signBase, bundledLibrary], 'codesign host dylib');
  runTool('codesign', [...signBase, appDir], 'codesign WindShare.app');
  runTool(
    'codesign',
    ['--verify', '--deep', '--strict', '--verbose=4', appDir],
    'codesign strict verification',
  );

  return {
    appDir,
    executablePath: bundledExecutable,
    libraryPath: bundledLibrary,
  };
}
