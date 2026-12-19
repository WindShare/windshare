import '../../node-runtime.mjs';
import { resolve } from 'node:path';
import { verifyDiskImageInput } from './disk-image.mjs';
import { completeSubmission, submitImageFromArchive } from './notary-submission.mjs';
import { resolveNotarizationPlan } from './plan.mjs';
import { takeDistributionCredentials, takeNotaryCredentials } from './signing.mjs';

if (import.meta.main) {
  const [action, input, output] = process.argv.slice(2);
  if (process.platform !== 'darwin' || !input || !output || !['submit', 'complete'].includes(action)) {
    throw new Error('On macOS run node desktop/install/macos/notary-release.mjs <submit|complete> <input-dir> <output-dir>');
  }
  const plan = resolveNotarizationPlan(process.env);
  if (action === 'submit') {
    const credentials = takeDistributionCredentials(process.env, plan.distribution);
    const archive = await verifyDiskImageInput(plan, resolve(input));
    await submitImageFromArchive({ plan, input: archive, directory: resolve(output), credentials });
  } else {
    await completeSubmission({
      plan, directory: resolve(input), outputDir: resolve(output), notary: takeNotaryCredentials(process.env),
    });
  }
}
