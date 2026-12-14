import '../../node-runtime.mjs';
import { copyFile, mkdir, mkdtemp, readdir, realpath, rm, symlink } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { sha256File, verifyArtifactChecksum, writeArtifactChecksums } from '../checksums.mjs';
import { signMacosAppBundle } from './bundle.mjs';
import { macosPayloadArchitecture, resolveMacosDiskImagePlan } from './plan.mjs';
import { completeNotarization, submitDiskImage } from './notarization.mjs';
import { prepareNotaryKey, runTool, takeDistributionCredentials, withDistributionSigning } from './signing.mjs';

export function createDiskImage({ source, image, id, signing }, run = runTool) {
  const app = join(source, id.appName);
  if (signing) signMacosAppBundle(app, id, signing, run);
  run('hdiutil', ['create', '-volname', id.bundleName, '-srcfolder', source,
    '-fs', 'HFS+', '-format', 'UDZO', image], 'create compressed disk image');
  if (signing) {
    run('codesign', ['--sign', signing.identity, '--keychain', signing.keychain,
      '--timestamp', '--identifier', `${id.bundleId}.dmg`, image], 'sign disk image');
    run('codesign', ['--verify', '--strict', image], 'verify signed disk image');
  }
}

export function verifyArchiveBundle(app, { appIdentity: id, arch, archiveName, imageName }, run = runTool) {
  const plist = join(app, 'Contents', 'Info.plist');
  const field = name => run('plutil', ['-extract', name, 'raw', '-o', '-', plist], name, true);
  if (field('CFBundleIdentifier') !== id.bundleId
    || (id.channel === 'release' && field('CFBundleVersion') !== id.bundleVersion)) {
    throw new Error(`Bundle identity does not match ${imageName}`);
  }
  const actualArch = macosPayloadArchitecture({
    executable: join(app, 'Contents', 'MacOS', 'windshare'),
    library: join(app, 'Contents', 'Frameworks', 'libwindshare_host.dylib'),
  }, run);
  if (actualArch !== arch) throw new Error(`Found ${actualArch} payload in ${archiveName}`);
  run('codesign', ['--verify', '--deep', '--strict', app]);
}

export async function withDiskImageWorkspace(action) {
  const work = await mkdtemp(join(tmpdir(), 'windshare-dmg-'));
  try {
    return await action(work);
  } finally {
    await rm(work, { recursive: true, force: true });
  }
}

export async function prepareDiskImage(plan, archiveDir, work, credentials, run = runTool) {
  const { appIdentity: id, archiveName, imageName, arch, distribution, checksumManifestName } = plan;
  const archive = join(archiveDir, archiveName);
  console.log(JSON.stringify({ event: 'macos_dmg_start', imageName, distribution, arch }));
  const archiveEntry = await verifyArtifactChecksum(archive, checksumManifestName);
  const source = join(work, 'volume');
  const app = join(source, id.appName);
  const image = join(work, imageName);
  // Finder copies only the app. Keep the archive's shell installer and all signing inputs off the volume.
  await mkdir(source, { mode: 0o755 });
  run('tar', ['-xzf', archive, '-C', source, '--', id.appName]);
  await symlink('/Applications', join(source, 'Applications'));
  verifyArchiveBundle(app, plan, run);
  await withDistributionSigning(work, credentials, signing =>
    createDiskImage({ source, image, id, signing }, run), run);
  return { image, archiveEntry };
}

export async function finalizeDiskImage({ plan, image, outputDir, submission, retainedEntries = [] }, run = runTool) {
  const { imageName, distribution, arch, checksumManifestName } = plan;
  if (distribution === 'notarized') {
    if (!submission) throw new Error('A notarized release requires an Apple submission');
    completeNotarization(image, submission.id, submission.notaryArgs, run);
    run('codesign', ['--verify', '--strict', image], 'verify stapled disk image');
  } else if (distribution !== 'unnotarized' || submission) {
    throw new Error('Inconsistent macOS distribution and Apple submission');
  }
  run('hdiutil', ['verify', image], 'verify disk image');
  // Stapling changes the image bytes. Only the final, verified image belongs in the release manifest.
  const digest = await sha256File(image);
  await mkdir(outputDir, { recursive: true });
  await copyFile(image, join(outputDir, imageName));
  await writeArtifactChecksums(outputDir, checksumManifestName, [{ hash: digest, filename: imageName }, ...retainedEntries]);
  const result = submission
    ? { appSigning: 'developer-id', imageSignature: 'developer-id', notarization: 'stapled', id: submission.id }
    : { appSigning: 'preserved', imageSignature: 'unsigned', notarization: 'not-submitted' };
  console.log(JSON.stringify({ event: 'macos_dmg_ready', imageName, distribution, arch, ...result, sha256: digest }));
}

async function packageDiskImage(plan, archiveDir, outputDir, credentials) {
  await withDiskImageWorkspace(async work => {
    const { image, archiveEntry } = await prepareDiskImage(plan, archiveDir, work, credentials);
    let submission;
    if (credentials) {
      const notaryArgs = await prepareNotaryKey(work, credentials.notary);
      submission = { id: submitDiskImage(image, notaryArgs), notaryArgs };
    }
    // Rebuilding a DMG in place must leave the verified input usable on the next run.
    await mkdir(outputDir, { recursive: true });
    const inPlace = plan.checksumManifestName && await realpath(archiveDir) === await realpath(outputDir);
    await finalizeDiskImage({ plan, image, outputDir, submission, retainedEntries: inPlace ? [archiveEntry] : [] });
  });
}

if (import.meta.main) {
  const [profile, archiveDir, outputDir, distribution] = process.argv.slice(2);
  if (process.platform !== 'darwin' || !outputDir || !distribution) {
    throw new Error('On macOS run node desktop/install/macos/dmg.mjs <debug|release> <archive-dir> <output-dir> <notarized|unnotarized>');
  }
  const plan = resolveMacosDiskImagePlan({
    channel: process.env.WINDSHARE_INSTALL_CHANNEL, profile, env: process.env,
  }, distribution, await readdir(archiveDir));
  const credentials = takeDistributionCredentials(process.env, distribution);
  await packageDiskImage(plan, resolve(archiveDir), resolve(outputDir), credentials);
}
