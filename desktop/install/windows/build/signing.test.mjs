import assert from 'node:assert/strict';
import { join } from 'node:path';
import test from 'node:test';
import { resolveWindowsPackagingPlan } from '../plan.mjs';
import { prepareWindowsPayload } from './payload.mjs';
import { innoSignTool } from './signing.mjs';

const sdk = { directory: 'SDK bin' };
const signingThumbprint = 'AB'.repeat(20);
const timestampUrl = 'https://tsa.example.org/path/$f?name=$p&value=$q';
const release = { registrationMode: 'classic', channel: 'release', releaseVersion: 'v1.2.3' };
const sparse = { registrationMode: 'sparse-msix', publisher: 'CN=WindShare' };

test('only signed release artifacts require a timestamp server', () => {
  for (const options of [{}, release, { registrationMode: 'sparse-msix' }]) {
    const plan = resolveWindowsPackagingPlan(options);
    assert.equal(plan.signing, null);
    assert.equal(innoSignTool(sdk, plan.signing), null);
    assert.throws(() => resolveWindowsPackagingPlan({ ...options, timestampUrl }), /SIGNING_THUMBPRINT/u);
  }
  for (const mode of [{}, sparse]) {
    const options = { ...release, ...mode, signingThumbprint };
    assert.throws(() => resolveWindowsPackagingPlan(options), /SIGNING_TIMESTAMP_URL/u);
    const local = resolveWindowsPackagingPlan({ ...options, releaseVersion: null, packageVersion: '1.2.3.0' });
    assert.equal(local.signing.timestampUrl, null);
    assert.ok(!innoSignTool(sdk, local.signing).option.includes('/tr'));
  }
});

test('reject invalid signing inputs before compilation', () => {
  for (const bad of ['file:///tsa', 'not a url', 'http://user:pass@host', 'https://tsa/"x', 'https://tsa/\n/x']) {
    assert.throws(() => resolveWindowsPackagingPlan({ signingThumbprint, timestampUrl: bad }), /SIGNING_TIMESTAMP_URL/u);
  }
  assert.throws(() => resolveWindowsPackagingPlan({ signingThumbprint: '1234 /a' }), /SIGNING_THUMBPRINT/u);
});

test('payload and Inno sign the same release with RFC 3161 and the selected SDK', () => {
  for (const mode of [{}, sparse]) {
    const plan = resolveWindowsPackagingPlan({ ...release, ...mode, signingThumbprint, timestampUrl });
    const commands = [];
    prepareWindowsPayload({ plan, sdk }, 'stage', (tool, args) => {
      commands.push([tool, ...args]);
      return { status: 0 };
    });
    assert.equal(commands.length, 2);
    assert.equal(commands[0][0], 'powershell.exe');
    const binaries = [
      'windshare.exe', 'windshare-probe.exe', 'windshare_desktop.dll', 'windshare_host.dll', 'windshare_shell.dll',
      ...(mode === sparse ? ['identity.msix'] : []),
    ];
    assert.deepEqual(commands[1], [
      join(sdk.directory, 'signtool.exe'), 'sign', '/fd', 'SHA256', '/sha1', signingThumbprint, '/s', 'My',
      '/tr', timestampUrl, '/td', 'SHA256', ...binaries.map(file => join('stage', file)),
    ]);
    const { option } = innoSignTool(sdk, plan.signing);
    assert.ok(option.includes('$$f?name=$$p&value=$$q'));
    assert.ok(option.includes('/tr') && option.includes('/td') && option.includes(signingThumbprint));
  }
});

test('unsigned builds skip SignTool and timestamp warnings stop a signed build', () => {
  const run = tool => ({ status: tool === 'powershell.exe' ? 0 : 2 });
  prepareWindowsPayload({ plan: resolveWindowsPackagingPlan(release), sdk }, 'stage', run);
  const plan = resolveWindowsPackagingPlan({ ...release, signingThumbprint, timestampUrl });
  assert.throws(() => prepareWindowsPayload({ plan, sdk }, 'stage', run), /signing failed.*exit 2/u);
});
