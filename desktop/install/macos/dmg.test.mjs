import assert from 'node:assert/strict';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { resolveDesktopPackagingPlan } from '../../package.mjs';
import { sealDiskImage } from './dmg.mjs';
import { takeDistributionCredentials, withDistributionSigning } from './signing.mjs';

const release = {
  WINDSHARE_INSTALL_CHANNEL: 'release',
  WINDSHARE_RELEASE_VERSION: 'v1.2.3',
};

function plan(arch, env = release, profile = 'release') {
  return resolveDesktopPackagingPlan({ platform: 'darwin', arch, argv: [profile], env });
}

test('macOS release tags bind the app, intermediate archive, and public DMG to one version and CPU', () => {
  for (const [nodeArch, arch] of [['x64', 'amd64'], ['arm64', 'arm64']]) {
    const { archiveName, macosConfig } = plan(nodeArch);
    const stem = `windshare-desktop-v1.2.3-darwin-${arch}`;
    assert.equal(archiveName, stem + '.tar.gz');
    assert.equal(macosConfig.imageName, stem + '.dmg');
    assert.equal(macosConfig.appIdentity.bundleVersion, '1.2.3');
    assert.equal(macosConfig.appIdentity.appName, 'WindShare.app');
  }
  assert.throws(() => plan('x64', { ...release, WINDSHARE_PACKAGE_VERSION: '1.2.4' }), /Conflicting/u);
  assert.throws(() => plan('arm64', { ...release, WINDSHARE_RELEASE_VERSION: 'v1.02.3' }), /canonical/u);
  assert.throws(() => plan('arm64', release, 'debug'), /release.*profile/u);
  assert.throws(() => plan('arm64', { WINDSHARE_RELEASE_VERSION: 'v1.2.3' }), /INSTALL_CHANNEL/u);
});

const inputs = {
  MACOS_CERTIFICATE_P12_BASE64: 'Y2VydA==',
  MACOS_CERTIFICATE_PASSWORD: 'fixture',
  MACOS_NOTARY_KEY_BASE64: 'a2V5',
  MACOS_NOTARY_KEY_ID: 'key-id',
  MACOS_NOTARY_ISSUER_ID: 'issuer',
};

test('only an entirely absent signing configuration permits ad-hoc distribution', () => {
  const empty = Object.fromEntries(Object.keys(inputs).map(name => [name, '']));
  assert.equal(takeDistributionCredentials(empty), null);
  for (const name of Object.keys(inputs)) {
    assert.throws(() => takeDistributionCredentials({ ...inputs, [name]: '' }), /Incomplete/u);
  }
  const env = { ...inputs, PATH: 'system' };
  assert.equal(takeDistributionCredentials(env).key.toString(), 'key');
  assert.deepEqual(env, { PATH: 'system' });
});

const image = 'windshare.dmg';
const source = 'volume';
const id = plan('arm64').macosConfig.appIdentity;

test('ad-hoc disk images reuse the verified app without contacting Apple', async () => {
  const tools = [];
  const run = (command, args) => tools.push([command, args[0]]);
  await withDistributionSigning('unused', null, signing => {
    sealDiskImage({ source, image, id, signing }, run);
  }, run);
  assert.deepEqual(tools, [['hdiutil', 'create'], ['hdiutil', 'verify']]);
});

test('distribution signs inside out, staples only accepted images and always removes the signing keychain', async t => {
  const work = await mkdtemp(join(tmpdir(), 'windshare-signing-test-'));
  t.after(() => rm(work, { recursive: true, force: true }));
  const credentials = takeDistributionCredentials({ ...inputs });
  for (const status of ['Accepted', 'Invalid']) {
    const events = [];
    const run = (command, args) => {
      if (args[0] === 'find-identity') return `1) ${'A'.repeat(40)} "Developer ID Application: Example"`;
      if (command === 'codesign' && args.includes('--sign')) {
        assert.ok(args.includes('--timestamp'));
        if (args.at(-1) !== image) assert.ok(args.includes('runtime'));
        events.push(args.at(-1));
      }
      if (args[0] === 'notarytool') {
        assert.ok(args.includes('--wait'));
        events.push('submit');
        return JSON.stringify({ id: 'test-id', status });
      }
      if (command === 'hdiutil' || args[0] === 'delete-keychain') events.push(args[0]);
      if (args[0] === 'stapler') events.push(args[1]);
    };
    const result = withDistributionSigning(work, credentials, signing => {
      sealDiskImage({ source, image, id, signing }, run);
    }, run);
    if (status === 'Accepted') await result;
    else await assert.rejects(result, /test-id.*Invalid/u);
    assert.deepEqual(events, [
      join(source, id.appName, 'Contents', 'Frameworks', 'libwindshare_host.dylib'),
      join(source, id.appName), 'create', image, 'submit',
      ...(status === 'Accepted' ? ['staple', 'validate', 'verify'] : []),
      'delete-keychain',
    ]);
  }
});
