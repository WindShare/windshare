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
    const code = result.error?.code ?? result.status ?? result.signal;
    throw Object.assign(new Error(`${label} failed (${code})`), { code });
  }
  return result.stdout?.trim();
}

const CERTIFICATE_INPUTS = ['MACOS_CERTIFICATE_P12_BASE64', 'MACOS_CERTIFICATE_PASSWORD'];
const NOTARY_INPUTS = ['MACOS_NOTARY_KEY_BASE64', 'MACOS_NOTARY_KEY_ID', 'MACOS_NOTARY_ISSUER_ID'];

function takeCredentials(env, required) {
  const values = {};
  // Strip all Apple inputs before invoking tar, hdiutil or any other child process.
  for (const name of [...CERTIFICATE_INPUTS, ...NOTARY_INPUTS]) {
    values[name] = env[name];
    delete env[name];
  }
  const unexpected = Object.keys(values).filter(name => values[name] && !required.includes(name));
  if (unexpected.length) throw new Error(`Unexpected macOS credentials: ${unexpected.join(', ')}`);
  const missing = required.filter(name => !values[name]?.trim());
  if (missing.length) throw new Error(`Incomplete macOS signing configuration. Missing ${missing.join(', ')}`);
  return values;
}

function notaryCredentials(values) {
  return {
    key: Buffer.from(values.MACOS_NOTARY_KEY_BASE64, 'base64'),
    keyId: values.MACOS_NOTARY_KEY_ID,
    issuer: values.MACOS_NOTARY_ISSUER_ID,
  };
}

export function takeNotaryCredentials(env) {
  return notaryCredentials(takeCredentials(env, NOTARY_INPUTS));
}

export function takeLocalResumeCredentials(env) {
  // Repeating the original local command may include the certificate. Recovery only needs the API key.
  for (const name of CERTIFICATE_INPUTS) delete env[name];
  return takeNotaryCredentials(env);
}

export function takeDistributionCredentials(env, distribution) {
  if (distribution === 'unnotarized') {
    takeCredentials(env, []);
    return null;
  }
  if (distribution !== 'notarized') throw new Error('Missing or unknown macOS distribution');
  const values = takeCredentials(env, [...CERTIFICATE_INPUTS, ...NOTARY_INPUTS]);
  return {
    certificate: Buffer.from(values.MACOS_CERTIFICATE_P12_BASE64, 'base64'),
    password: values.MACOS_CERTIFICATE_PASSWORD,
    notary: notaryCredentials(values),
  };
}

export async function prepareNotaryKey(directory, { key, keyId, issuer }) {
  const path = join(directory, 'AuthKey.p8');
  await writeFile(path, key, { mode: 0o600 });
  return ['--key', path, '--key-id', keyId, '--issuer', issuer];
}

export async function withDistributionSigning(directory, credentials, build, run = runTool) {
  if (!credentials) return build(null);

  const keychain = join(directory, 'signing.keychain-db');
  const p12 = join(directory, 'developer-id.p12');
  const password = randomBytes(32).toString('hex');
  await writeFile(p12, credentials.certificate, { mode: 0o600 });
  run('security', ['create-keychain', '-p', password, keychain]);
  try {
    run('security', ['unlock-keychain', '-p', password, keychain]);
    run('security', ['import', p12, '-k', keychain, '-P', credentials.password, '-T', '/usr/bin/codesign']);
    run('security', ['set-key-partition-list', '-S', 'apple-tool:,apple:,codesign:', '-s', '-k', password, keychain]);
    const identities = run('security', ['find-identity', '-v', '-p', 'codesigning', keychain], 'find signing identity', true);
    const matches = [...identities.matchAll(/\b([A-Fa-f0-9]{40}) "Developer ID Application: /gu)];
    if (matches.length !== 1) throw new Error('Expected exactly one valid Developer ID Application identity');
    return await build({ identity: matches[0][1], keychain });
  } finally {
    run('security', ['delete-keychain', keychain]);
  }
}
