import { copyFile, mkdir, mkdtemp, rm, symlink } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { sha256File, verifyArtifactChecksum, writeChecksumManifest } from '../checksums.mjs';
import { signMacosAppBundle } from './bundle.mjs';
import { resolveMacosDiskImagePlan } from './plan.mjs';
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
  // An unchanged archive can already carry a local certificate signature.
  return signing
    ? { appSigning: 'developer-id', imageSignature: 'developer-id', notarization: 'stapled' }
    : { appSigning: 'preserved', imageSignature: 'unsigned', notarization: 'not-submitted' };
}

async function packageDiskImage(plan, archiveDir, outputDir, credentials) {
  const { appIdentity: id, archiveName, imageName, arch, distribution, archiveManifest, imageManifest } = plan;
  const archive = join(archiveDir, archiveName);
  console.log(JSON.stringify({ event: 'macos_dmg_start', imageName, distribution, arch }));
  if (archiveDir === outputDir && [imageName, imageManifest].includes(archiveManifest)) {
    throw new Error('DMG output would overwrite the archive checksum manifest');
  }
  await verifyArtifactChecksum(archive, archiveManifest);

  const work = await mkdtemp(join(tmpdir(), 'windshare-dmg-'));
  const source = join(work, 'volume');
  const app = join(source, id.appName);
  const image = join(work, imageName);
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
    const result = await withDistributionSigning(work, credentials, signing =>
      sealDiskImage({ source, image, id, signing }));

    // Stapling changes the image bytes. Only the final, verified image belongs in the release manifest.
    const digest = await sha256File(image);
    await mkdir(outputDir, { recursive: true });
    await copyFile(image, join(outputDir, imageName));
    await writeChecksumManifest(join(outputDir, imageManifest), [{ hash: digest, filename: imageName }]);
    console.log(JSON.stringify({ event: 'macos_dmg_ready', imageName, distribution, arch, ...result, sha256: digest }));
  } finally {
    await rm(work, { recursive: true, force: true });
  }
}

if (import.meta.main) {
  const [profile, archiveDir, outputDir, distribution] = process.argv.slice(2);
  if (process.platform !== 'darwin' || !outputDir || !distribution) {
    throw new Error('On macOS run node desktop/install/macos/dmg.mjs <debug|release> <archive-dir> <output-dir> <notarized|unnotarized>');
  }
  const plan = resolveMacosDiskImagePlan({
    channel: process.env.WINDSHARE_INSTALL_CHANNEL, profile, architecture: process.arch, env: process.env,
  }, distribution);
  const credentials = takeDistributionCredentials(process.env, distribution);
  await packageDiskImage(plan, resolve(archiveDir), resolve(outputDir), credentials);
}
