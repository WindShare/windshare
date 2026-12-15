import { copyFile, mkdir, mkdtemp, rm, symlink } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { sha256File, verifyArtifactChecksum, writeArtifactChecksums } from '../checksums.mjs';
import { signMacosAppBundle } from './bundle.mjs';
import { macosBundleVersions } from './entries.mjs';
import { macosPayloadArchitecture } from './plan.mjs';
import { completeNotarization } from './notarization.mjs';
import { runTool, withDistributionSigning } from './signing.mjs';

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

export function verifyArchiveBundle(app, plan, run = runTool) {
  const { expectedApp, expectedBundleVersion, arch, archiveName } = plan;
  const plist = join(app, 'Contents', 'Info.plist');
  const readField = (name, expected) => {
    const actual = run('plutil', ['-extract', name, 'raw', '-o', '-', plist], name, true);
    if (expected !== null && actual !== expected) {
      throw new Error(`${archiveName}: expected ${name} "${expected}", found "${actual}"`);
    }
    return actual;
  };
  const bundleId = readField('CFBundleIdentifier', expectedApp.bundleId);
  const bundleVersion = readField('CFBundleVersion', expectedBundleVersion);
  const version = readField('CFBundleShortVersionString', macosBundleVersions(bundleVersion).version);
  const actualArch = macosPayloadArchitecture({
    executable: join(app, 'Contents', 'MacOS', 'windshare'),
    library: join(app, 'Contents', 'Frameworks', 'libwindshare_host.dylib'),
  }, run);
  if (actualArch !== arch) throw new Error(`Found ${actualArch} payload in ${archiveName}`);
  run('codesign', ['--verify', '--deep', '--strict', app]);
  return { ...expectedApp, bundleId, version, bundleVersion, arch: actualArch };
}

export async function withDiskImageWorkspace(action) {
  const work = await mkdtemp(join(tmpdir(), 'windshare-dmg-'));
  try {
    return await action(work);
  } finally {
    await rm(work, { recursive: true, force: true });
  }
}

export async function verifyDiskImageInput(plan, archiveDir) {
  const archive = join(archiveDir, plan.archiveName);
  const entry = await verifyArtifactChecksum(archive, plan.checksumManifestName);
  return { archive, entry };
}

export async function prepareDiskImage(plan, input, work, credentials, run = runTool) {
  const { expectedApp, archiveName, imageName, arch, distribution } = plan;
  console.log(JSON.stringify({ event: 'macos_dmg_start', imageName, distribution, arch }));
  const source = join(work, 'volume');
  const app = join(source, expectedApp.appName);
  const image = join(work, imageName);
  // Finder copies only the app. Keep the archive's shell installer and all signing inputs off the volume.
  await mkdir(source, { mode: 0o755 });
  run('tar', ['-xzf', input.archive, '-C', source, '--', expectedApp.appName]);
  await symlink('/Applications', join(source, 'Applications'));
  const id = verifyArchiveBundle(app, plan, run);
  console.log(JSON.stringify({
    event: 'macos_archive_verified', archiveName, imageName, arch: id.arch,
    bundleId: id.bundleId, shortVersion: id.version, bundleVersion: id.bundleVersion,
  }));
  await withDistributionSigning(work, credentials, signing =>
    createDiskImage({ source, image, id, signing }, run), run);
  return image;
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
