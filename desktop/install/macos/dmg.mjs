import '../../node-runtime.mjs';
import { lstat, mkdir, readdir, realpath } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { finalizeDiskImage, prepareDiskImage, verifyDiskImageInput, withDiskImageWorkspace } from './disk-image.mjs';
import { completeSubmission, removeCompletedSubmission, submitImageFromArchive } from './notary-submission.mjs';
import { resolveMacosDiskImagePlan } from './plan.mjs';
import { takeDistributionCredentials, takeLocalResumeCredentials } from './signing.mjs';

async function hasSubmission(directory) {
  const info = await lstat(directory).catch(error => {
    if (error.code !== 'ENOENT') throw error;
  });
  if (!info) return false;
  if (!info.isDirectory()) throw new Error(`Expected a submission directory at ${directory}`);
  return true;
}

export async function packageDiskImage(plan, archiveDir, outputDir, env, tools = {}) {
  const input = await verifyDiskImageInput(plan, archiveDir);
  await mkdir(outputDir, { recursive: true });
  // An in-place build must leave the verified archive usable for another attempt.
  const inPlace = plan.checksumManifestName && await realpath(archiveDir) === await realpath(outputDir);
  const retainedEntries = inPlace ? [input.entry] : [];
  if (plan.distribution === 'unnotarized') {
    const credentials = takeDistributionCredentials(env, plan.distribution);
    return withDiskImageWorkspace(async work => {
      const image = await prepareDiskImage(plan, input, work, credentials, tools.run);
      await finalizeDiskImage({ plan, image, outputDir, retainedEntries }, tools.run);
    });
  }

  // Development names are stable across rebuilds. Resume only the exact archive that was signed.
  const directory = join(outputDir, `.${plan.imageName}.notary`);
  const request = {
    ...plan,
    submissionIdentity: {
      archiveName: plan.archiveName, archiveSha256: input.entry.hash,
      arch: plan.arch, expectedBundleVersion: plan.expectedBundleVersion,
    },
  };
  const resume = await hasSubmission(directory);
  console.log(JSON.stringify({ event: 'macos_local_notarization', directory, resume, imageName: plan.imageName }));
  let notary;
  if (resume) {
    notary = takeLocalResumeCredentials(env);
  } else {
    const credentials = takeDistributionCredentials(env, plan.distribution);
    await submitImageFromArchive({ plan: request, input, directory, credentials }, tools);
    notary = credentials.notary;
  }

  try {
    await completeSubmission({ plan: request, directory, outputDir, retainedEntries, notary }, tools.run);
  } catch (error) {
    console.error(JSON.stringify({ event: 'macos_submission_retained', directory, imageName: plan.imageName }));
    throw error;
  }
  await removeCompletedSubmission(request, directory);
}

if (import.meta.main) {
  const [profile, archiveDir, outputDir, distribution] = process.argv.slice(2);
  if (process.platform !== 'darwin' || !outputDir || !distribution) {
    throw new Error('On macOS run node desktop/install/macos/dmg.mjs <debug|release> <archive-dir> <output-dir> <notarized|unnotarized>');
  }
  const plan = resolveMacosDiskImagePlan({
    channel: process.env.WINDSHARE_INSTALL_CHANNEL, profile, env: process.env,
  }, distribution, await readdir(archiveDir));
  await packageDiskImage(plan, resolve(archiveDir), resolve(outputDir), process.env);
}
