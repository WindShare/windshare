import '../../node-runtime.mjs';
import { copyFile, mkdir, readFile, realpath, writeFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { sha256File } from '../checksums.mjs';
import { finalizeDiskImage, prepareDiskImage, withDiskImageWorkspace } from './dmg.mjs';
import { requireSubmissionId, submitDiskImage } from './notarization.mjs';
import { resolveNotarizationPlan } from './plan.mjs';
import { prepareNotaryKey, runTool, takeDistributionCredentials, takeNotaryCredentials } from './signing.mjs';

const RECEIPT = 'submission.json';

function submissionIdentity({ version, commitSha, arch, runId }) {
  // GitHub keeps the run ID across attempts. A new dispatch must create its own submission.
  return { version, commitSha, arch, runId };
}

export async function submitReleaseImage(plan, image, directory, notaryArgs, run = runTool) {
  // Keep the upload directory separate from both the mounted payload and signing material.
  await mkdir(directory, { recursive: true });
  const signedImage = join(directory, plan.imageName);
  await copyFile(image, signedImage);
  const signedImageSha256 = await sha256File(signedImage);
  const submissionId = submitDiskImage(signedImage, notaryArgs, run);
  const receipt = { ...submissionIdentity(plan), signedImageSha256, submissionId };
  await writeFile(join(directory, RECEIPT), JSON.stringify(receipt) + '\n');
  console.log(JSON.stringify({ event: 'macos_notarization_saved', ...receipt }));
}

export async function completeReleaseImage(plan, directory, outputDir, notary, run = runTool) {
  const receipt = JSON.parse(await readFile(join(directory, RECEIPT), 'utf8'));
  for (const [field, expected] of Object.entries(submissionIdentity(plan))) {
    if (receipt?.[field] !== expected) throw new Error(`Notarization submission mismatch: ${field}`);
  }
  const id = requireSubmissionId(receipt.submissionId);
  await mkdir(outputDir, { recursive: true });
  if (await realpath(directory) === await realpath(outputDir)) throw new Error('Preserve the signed submission directory');

  await withDiskImageWorkspace(async work => {
    // Stapling mutates the image. A failed validation or upload must leave retries reproducible.
    const image = join(work, plan.imageName);
    await copyFile(join(directory, plan.imageName), image);
    if (await sha256File(image) !== receipt.signedImageSha256) {
      throw new Error(`Signed disk image checksum mismatch for submission ${id}`);
    }
    console.log(JSON.stringify({ event: 'macos_notarization_restored', ...submissionIdentity(plan), id }));
    const notaryArgs = await prepareNotaryKey(work, notary);
    await finalizeDiskImage({ plan, image, outputDir, submission: { id, notaryArgs } }, run);
  });
}

if (import.meta.main) {
  const [action, input, output] = process.argv.slice(2);
  if (process.platform !== 'darwin' || !input || !output || !['submit', 'complete'].includes(action)) {
    throw new Error('On macOS run node desktop/install/macos/notary-release.mjs <submit|complete> <input-dir> <output-dir>');
  }
  const plan = resolveNotarizationPlan(process.env);
  if (action === 'submit') {
    const credentials = takeDistributionCredentials(process.env, plan.distribution);
    await withDiskImageWorkspace(async work => {
      const { image } = await prepareDiskImage(plan, resolve(input), work, credentials);
      const args = await prepareNotaryKey(work, credentials.notary);
      await submitReleaseImage(plan, image, resolve(output), args);
    });
  } else {
    await completeReleaseImage(plan, resolve(input), resolve(output), takeNotaryCredentials(process.env));
  }
}
