import { spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { writeFile } from 'node:fs/promises';
import { join } from 'node:path';

export const AD_HOC_SIGNING_IDENTITY = '-';

export function runTool(command, args, label = command, capture = false) {
  const result = spawnSync(command, args, {
    encoding: 'utf8', stdio: ['ignore', capture ? 'pipe' : 'inherit', 'inherit'],
  });
  // Native tool errors can include the full argv, including keychain passwords.
  if (result.error || result.status !== 0) {
    throw new Error(`${label} failed (${result.error?.code ?? result.status ?? result.signal})`);
  }
  return result.stdout?.trim();
}

// Leave time for stapling, smoke checks, and cleanup within the release job.
const NOTARY_WAIT_TIMEOUT = '30m';

const SIGNING_INPUTS = [
  'MACOS_CERTIFICATE_P12_BASE64', 'MACOS_CERTIFICATE_PASSWORD',
  'MACOS_NOTARY_KEY_BASE64', 'MACOS_NOTARY_KEY_ID', 'MACOS_NOTARY_ISSUER_ID',
];

export function takeDistributionCredentials(env, distribution) {
  const values = Object.fromEntries(SIGNING_INPUTS.map(name => [name, env[name]]));
  // Do not pass the original credentials to tar, hdiutil, or other child processes.
  for (const name of SIGNING_INPUTS) delete env[name];
  if (distribution === 'unnotarized') {
    if (SIGNING_INPUTS.some(name => values[name])) {
      throw new Error('Unexpected distribution credentials for an unnotarized image');
    }
    return null;
  }
  if (distribution !== 'notarized') throw new Error('Missing or unknown macOS distribution');
  const missing = SIGNING_INPUTS.filter(name => !values[name]?.trim());
  if (missing.length) throw new Error(`Incomplete macOS signing configuration. Missing ${missing.join(', ')}`);
  return {
    certificate: Buffer.from(values.MACOS_CERTIFICATE_P12_BASE64, 'base64'),
    password: values.MACOS_CERTIFICATE_PASSWORD,
    key: Buffer.from(values.MACOS_NOTARY_KEY_BASE64, 'base64'),
    keyId: values.MACOS_NOTARY_KEY_ID,
    issuer: values.MACOS_NOTARY_ISSUER_ID,
  };
}

export async function withDistributionSigning(directory, credentials, build, run = runTool) {
  if (!credentials) return build(null);

  const keychain = join(directory, 'signing.keychain-db');
  const p12 = join(directory, 'developer-id.p12');
  const key = join(directory, 'AuthKey.p8');
  const password = randomBytes(32).toString('hex');
  await writeFile(p12, credentials.certificate, { mode: 0o600 });
  await writeFile(key, credentials.key, { mode: 0o600 });
  run('security', ['create-keychain', '-p', password, keychain]);
  try {
    run('security', ['unlock-keychain', '-p', password, keychain]);
    run('security', ['import', p12, '-k', keychain, '-P', credentials.password, '-T', '/usr/bin/codesign']);
    run('security', ['set-key-partition-list', '-S', 'apple-tool:,apple:,codesign:', '-s', '-k', password, keychain]);
    const identities = run('security', ['find-identity', '-v', '-p', 'codesigning', keychain], 'find signing identity', true);
    const matches = [...identities.matchAll(/\b([A-Fa-f0-9]{40}) "Developer ID Application: /gu)];
    if (matches.length !== 1) throw new Error('Expected exactly one valid Developer ID Application identity');
    return await build({
      identity: matches[0][1],
      keychain,
      notaryArgs: ['--key', key, '--key-id', credentials.keyId, '--issuer', credentials.issuer],
    });
  } finally {
    run('security', ['delete-keychain', keychain]);
  }
}

export function notarizeDiskImage(image, notaryArgs, run = runTool) {
  const options = [...notaryArgs, '--output-format', 'json'];
  const submission = run('xcrun', ['notarytool', 'submit', image, ...options], 'submit disk image for notarization', true);
  const { id } = JSON.parse(submission);
  if (!id) throw new Error('Apple did not return a notarization submission ID');
  // A timed-out wait can be diagnosed with the original submission ID.
  console.log(JSON.stringify({ event: 'macos_notarization_submitted', image, id }));
  const result = run('xcrun', [
    'notarytool', 'wait', id, ...options, '--timeout', NOTARY_WAIT_TIMEOUT,
  ], `wait for notarization ${id}`, true);
  const { status } = JSON.parse(result);
  console.log(JSON.stringify({ event: 'macos_notarization', image, id, status }));
  // A completed submission can be rejected even when notarytool exits successfully.
  if (status !== 'Accepted') throw new Error(`Apple notarization failed for submission ${id} (${status})`);
  run('xcrun', ['stapler', 'staple', image]);
  run('xcrun', ['stapler', 'validate', image]);
}
