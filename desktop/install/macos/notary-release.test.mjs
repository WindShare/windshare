import assert from 'node:assert/strict';
import { appendFileSync } from 'node:fs';
import { mkdtemp, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { sha256File, verifyArtifactChecksum } from '../checksums.mjs';
import { finalizeDiskImage } from './disk-image.mjs';
import { completeNotarization, submitDiskImage } from './notarization.mjs';
import { completeSubmission, submitAndSaveImage } from './notary-submission.mjs';
import { resolveNotarizationPlan } from './plan.mjs';

const env = {
  WINDSHARE_INSTALL_CHANNEL: 'release', WINDSHARE_RELEASE_VERSION: 'v1.2.3',
  WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: 'SHA256SUMS-desktop-macos-arm64',
  RELEASE_COMMIT_SHA: 'a'.repeat(40), GITHUB_RUN_ID: '12345', ARCH: 'arm64',
  MACOS_DISTRIBUTION: 'notarized',
};
const plan = resolveNotarizationPlan(env);
const id = 'a8cb0765-026e-4bbc-b601-4779ca53153e';
const notary = { key: Buffer.from('fixture'), keyId: 'key-id', issuer: 'issuer' };

async function submission(t) {
  const root = await mkdtemp(join(tmpdir(), 'windshare-notary-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const image = join(root, plan.imageName);
  const directory = join(root, 'checkpoint');
  const output = join(root, 'assets');
  const calls = [];
  await writeFile(image, 'signed');
  await submitAndSaveImage(plan, image, directory, [], (command, args) => {
    calls.push([command, args[0], args[1]]);
    assert.equal(args[2], join(directory, plan.imageName));
    assert.ok(!args.includes('--wait'));
    return JSON.stringify({ id });
  });
  const path = join(directory, 'submission.json');
  const receipt = JSON.parse(await readFile(path, 'utf8'));
  return { directory, output, calls, path, receipt, signed: join(directory, plan.imageName) };
}

test('a timeout and a network interruption resume the same signed bytes and original Apple request', async t => {
  const { directory, output, calls, receipt, signed } = await submission(t);
  assert.deepEqual((await readdir(directory)).sort(), ['submission.json', plan.imageName]);
  assert.deepEqual(receipt, {
    runId: env.GITHUB_RUN_ID, commitSha: env.RELEASE_COMMIT_SHA, version: env.WINDSHARE_RELEASE_VERSION,
    arch: env.ARCH, signedImageSha256: await sha256File(signed), submissionId: id,
  });
  for (const [code, reason] of [[124, /timed out/u], ['ECONNRESET', /query failed/u], [null, null]]) {
    const run = (command, args) => {
      if (args[0] === 'notarytool') {
        calls.push([command, args[0], args[1], args[2]]);
        assert.ok(args.includes('--timeout'));
        if (code) throw Object.assign(new Error('interrupted'), { code });
        return JSON.stringify({ id: id.toUpperCase(), status: 'Accepted' });
      }
      if (args[0] === 'stapler') {
        calls.push([command, args[0], args[1]]);
        if (args[1] === 'staple') appendFileSync(args[2], '+ticket');
      } else {
        calls.push([command, args[0]]);
      }
    };
    const result = completeSubmission({ plan, directory, outputDir: output, notary }, run);
    if (reason) {
      await assert.rejects(result, reason);
      assert.deepEqual(await readdir(output), []);
    } else {
      await result;
    }
  }
  assert.deepEqual(calls, [
    ['xcrun', 'notarytool', 'submit'],
    ...Array(3).fill(['xcrun', 'notarytool', 'wait', id]),
    ['xcrun', 'stapler', 'staple'], ['xcrun', 'stapler', 'validate'],
    ['codesign', '--verify'], ['hdiutil', 'verify'],
  ]);
  const final = join(output, plan.imageName);
  assert.equal(await readFile(signed, 'utf8'), 'signed');
  assert.equal(await readFile(final, 'utf8'), 'signed+ticket');
  const { hash } = await verifyArtifactChecksum(final, plan.checksumManifestName);
  assert.notEqual(hash, receipt.signedImageSha256);
});

test('a notarized image cannot be finalized without a submission', async t => {
  const { output, signed } = await submission(t);
  await assert.rejects(
    finalizeDiskImage({ plan, image: signed, outputDir: output }, assert.fail),
    /requires an Apple submission/u,
  );
});

for (const failure of ['stapler staple', 'stapler validate', 'codesign', 'hdiutil']) {
  test(`${failure} failure leaves no release files and retries the original submission`, async t => {
    const { directory, output, signed } = await submission(t);
    let waits = 0;
    const run = (command, args) => {
      if (args[0] === 'notarytool') {
        assert.deepEqual(args.slice(1, 3), ['wait', id]);
        waits++;
        return JSON.stringify({ id, status: 'Accepted' });
      }
      const step = command === 'xcrun' ? args.slice(0, 2).join(' ') : command;
      // Even a failed staple may have modified its input before returning an error.
      if (step === 'stapler staple') appendFileSync(args[2], '+ticket');
      if (step === failure && waits === 1) throw new Error('injected failure');
    };
    const complete = () => completeSubmission({ plan, directory, outputDir: output, notary }, run);
    await assert.rejects(complete(), /injected failure/u);
    assert.deepEqual(await readdir(output), []);
    assert.equal(await readFile(signed, 'utf8'), 'signed');

    await complete();
    assert.equal(waits, 2);
    assert.equal(await readFile(signed, 'utf8'), 'signed');
    const final = join(output, plan.imageName);
    assert.equal(await readFile(final, 'utf8'), 'signed+ticket');
    await verifyArtifactChecksum(final, plan.checksumManifestName);
  });
}

test('wrong release, workflow, CPU, submission ID or image is rejected before contacting Apple', async t => {
  const { directory, output, path, receipt, signed } = await submission(t);
  let invocations = 0;
  const resume = () => completeSubmission({ plan, directory, outputDir: output, notary }, () => { invocations++; });
  for (const [field, value] of Object.entries({
    version: 'v1.2.4', commitSha: 'b'.repeat(40), runId: '12346', arch: 'amd64', submissionId: 'invalid',
  })) {
    await writeFile(path, JSON.stringify({ ...receipt, [field]: value }));
    await assert.rejects(resume(), /submission mismatch|invalid Apple/u);
  }
  await writeFile(path, JSON.stringify(receipt));
  await writeFile(signed, 'different');
  await assert.rejects(resume(), /checksum mismatch/u);
  assert.equal(invocations, 0);
});

test('Apple rejection stays terminal even when the diagnostic log is unavailable', () => {
  for (const status of ['Invalid', 'Rejected']) {
    const calls = [];
    const run = (_, args) => {
      calls.push([args[1], args[2]]);
      if (args[1] === 'log') {
        if (status === 'Invalid') throw new Error('log unavailable');
        return JSON.stringify({ issues: [{ message: 'Invalid signature', severity: 'error', path: 'app' }] });
      }
      return JSON.stringify({ id, status });
    };
    assert.throws(() => completeNotarization('image.dmg', id, [], run), new RegExp(id + '.*' + status, 'u'));
    assert.deepEqual(calls, [['wait', id], ['log', id]]);
  }
});

test('no implicit retry on ambiguous submission and no ticket on an unconfirmed decision', () => {
  let attempts = 0;
  assert.throws(() => submitDiskImage('image.dmg', [], () => { attempts++; return '{}'; }), /No confirmed/u);
  assert.equal(attempts, 1);
  for (const response of [{ id, status: 'In Progress' }, { id: id.replace('a8cb', 'bbbb'), status: 'Accepted' }]) {
    const run = (_, args) => {
      assert.equal(args[1], 'wait');
      return JSON.stringify(response);
    };
    assert.throws(() => completeNotarization('image.dmg', id, [], run), /Unconfirmed|different submission/u);
  }
});

test('CI submissions require an explicit release context and supported architecture', () => {
  for (const name of ['RELEASE_COMMIT_SHA', 'GITHUB_RUN_ID', 'WINDSHARE_RELEASE_VERSION', 'ARCH', 'MACOS_DISTRIBUTION']) {
    assert.throws(() => resolveNotarizationPlan({ ...env, [name]: undefined }));
  }
  const intel = resolveNotarizationPlan({ ...env, ARCH: 'amd64' });
  assert.equal(intel.imageName, 'windshare-desktop-v1.2.3-darwin-amd64.dmg');
  assert.throws(() => resolveNotarizationPlan({ ...env, MACOS_DISTRIBUTION: 'unnotarized' }), /notarized/u);
});
