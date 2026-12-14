import { copyFile, mkdir, readFile, realpath, rmdir, unlink, writeFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { sha256File } from '../checksums.mjs';
import { finalizeDiskImage, prepareDiskImage, withDiskImageWorkspace } from './disk-image.mjs';
import { requireSubmissionId, submitDiskImage } from './notarization.mjs';
import { prepareNotaryKey, runTool } from './signing.mjs';

const RECEIPT = 'submission.json';

export async function submitImageFromArchive({ plan, input, directory, credentials }, { prepare = prepareDiskImage, run = runTool } = {}) {
  await withDiskImageWorkspace(async work => {
    const image = await prepare(plan, input, work, credentials, run);
    const args = await prepareNotaryKey(work, credentials.notary);
    await submitAndSaveImage(plan, image, directory, args, run);
  });
}

export async function submitAndSaveImage(plan, image, directory, notaryArgs, run = runTool) {
  // Claim a fresh directory before contacting Apple. Concurrent commands must never replace a pending image.
  await mkdir(dirname(directory), { recursive: true });
  await mkdir(directory, { mode: 0o700 });
  const signedImage = join(directory, plan.imageName);
  await copyFile(image, signedImage);
  const signedImageSha256 = await sha256File(signedImage);
  const submissionId = submitDiskImage(signedImage, notaryArgs, run);
  const receipt = { ...plan.submissionIdentity, signedImageSha256, submissionId };
  await writeFile(join(directory, RECEIPT), JSON.stringify(receipt) + '\n');
  console.log(JSON.stringify({ event: 'macos_notarization_saved', ...receipt }));
}

export async function completeSubmission({ plan, directory, outputDir, notary, retainedEntries }, run = runTool) {
  const raw = await readFile(join(directory, RECEIPT), 'utf8').catch(error => {
    if (error.code !== 'ENOENT') throw error;
    throw new Error(`Missing submission receipt in ${directory}. Check notarytool history before resubmitting.`);
  });
  const receipt = JSON.parse(raw);
  for (const [field, expected] of Object.entries(plan.submissionIdentity)) {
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
    console.log(JSON.stringify({ event: 'macos_notarization_restored', ...plan.submissionIdentity, id }));
    const notaryArgs = await prepareNotaryKey(work, notary);
    await finalizeDiskImage({ plan, image, outputDir, retainedEntries, submission: { id, notaryArgs } }, run);
  });
}

export async function removeCompletedSubmission(plan, directory) {
  // Only remove the files we created. A user may have saved diagnostics alongside the receipt.
  await unlink(join(directory, plan.imageName));
  await unlink(join(directory, RECEIPT));
  await rmdir(directory);
}
