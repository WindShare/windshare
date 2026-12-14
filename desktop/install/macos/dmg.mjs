import { appendFile, copyFile, mkdir, mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { sha256File } from '../checksums.mjs';
import { signMacosAppBundle } from './bundle.mjs';
import { resolveMacosPackagingPlan } from './plan.mjs';
import { notarizeDiskImage, runTool, takeDistributionCredentials, withDistributionSigning } from './signing.mjs';

export function sealDiskImage({ source, image, id, signing }, run = runTool) {
  const app = join(source, id.appName);
  if (signing) signMacosAppBundle(app, id, signing, run);
  run('hdiutil', ['create', '-volname', id.bundleName, '-srcfolder', source,
    '-fs', 'HFS+', '-format', 'UDZO', image], 'create compressed disk image');
  if (signing) {
    run('codesign', ['--sign', signing.identity, '--keychain', signing.keychain,
      '--timestamp', '--identifier', `${id.bundleId}.dmg`, image], 'sign disk image');
    notarizeDiskImage(image, signing.notaryArgs, run);
    run('codesign', ['--verify', '--strict', image], 'verify signed disk image');
  }
  run('hdiutil', ['verify', image], 'verify disk image');
}

async function packageDiskImage(plan, archiveDir, outputDir, credentials) {
  const { appIdentity: id, archiveName, imageName, arch } = plan;
  const archive = join(archiveDir, archiveName);
  const expected = (await readFile(archive + '.sha256', 'utf8')).trim();
  const actual = await sha256File(archive);
  if (expected !== actual) throw new Error(`Archive checksum mismatch: ${archiveName}`);

  const work = await mkdtemp(join(tmpdir(), 'windshare-dmg-'));
  const source = join(work, 'volume');
  const app = join(source, id.appName);
  const image = join(work, imageName);
  const mode = credentials ? 'notarized' : 'ad-hoc';
  console.log(JSON.stringify({ event: 'macos_dmg_start', imageName, mode, arch }));
  try {
    // Finder copies only the app. Keep the archive's shell installer and all signing inputs off the volume.
    await mkdir(source, { mode: 0o755 });
    runTool('tar', ['-xzf', archive, '-C', source, '--', id.appName]);
    await symlink('/Applications', join(source, 'Applications'));
    const plist = join(app, 'Contents', 'Info.plist');
    const field = name => runTool('plutil', ['-extract', name, 'raw', '-o', '-', plist], name, true);
    if (field('CFBundleIdentifier') !== id.bundleId
      || (id.channel === 'release' && field('CFBundleVersion') !== id.bundleVersion)) {
      throw new Error(`Bundle identity does not match ${imageName}`);
    }
    runTool('codesign', ['--verify', '--deep', '--strict', app]);
    await withDistributionSigning(work, credentials, signing => sealDiskImage({ source, image, id, signing }));

    // Stapling changes the image bytes. Only the final, verified image belongs in the release manifest.
    const digest = await sha256File(image);
    await mkdir(outputDir, { recursive: true });
    await copyFile(image, join(outputDir, imageName));
    await writeFile(join(outputDir, `SHA256SUMS-desktop-macos-${arch}`), `${digest}  ${imageName}\n`);
    console.log(JSON.stringify({ event: 'macos_dmg_ready', imageName, mode, arch, sha256: digest }));
    return mode;
  } finally {
    await rm(work, { recursive: true, force: true });
  }
}

if (import.meta.main) {
  const [profile, archiveDir, outputDir] = process.argv.slice(2);
  if (process.platform !== 'darwin' || !outputDir) {
    throw new Error('On macOS run node desktop/install/macos/dmg.mjs <debug|release> <archive-dir> <output-dir>');
  }
  const plan = resolveMacosPackagingPlan({
    channel: process.env.WINDSHARE_INSTALL_CHANNEL, profile, architecture: process.arch, env: process.env,
  });
  const credentials = takeDistributionCredentials(process.env);
  const mode = await packageDiskImage(plan, resolve(archiveDir), resolve(outputDir), credentials);
  if (process.env.GITHUB_OUTPUT) await appendFile(process.env.GITHUB_OUTPUT, `mode=${mode}\n`);
}
