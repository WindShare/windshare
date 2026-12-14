import assert from 'node:assert/strict';
import { appendFileSync } from 'node:fs';
import { mkdtemp, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import macosRelease from '../../../testdata/release/macos-dmg.json' with { type: 'json' };
import { resolveDesktopPackagingPlan } from '../../package.mjs';
import { sha256File, verifyArtifactChecksum, writeArtifactChecksums } from '../checksums.mjs';
import { packageDiskImage } from './dmg.mjs';
import { resolveMacosDiskImagePlan } from './plan.mjs';
import { createDiskImage, finalizeDiskImage, verifyArchiveBundle } from './disk-image.mjs';
import { takeDistributionCredentials, takeNotaryCredentials, withDistributionSigning } from './signing.mjs';

const release = {
  WINDSHARE_INSTALL_CHANNEL: 'release',
  WINDSHARE_RELEASE_VERSION: macosRelease.version,
};

function plan(arch, env = release, profile = 'release') {
  return resolveDesktopPackagingPlan({ platform: 'darwin', arch, argv: [profile], env });
}

test('macOS release tags bind the app, intermediate archive, and public DMG to one version and CPU', () => {
  for (const [cpu, arch] of [['x86_64', 'amd64'], ['arm64', 'arm64']]) {
    const { macosConfig } = plan(cpu === 'arm64' ? 'x64' : 'arm64');
    const { archiveName } = macosConfig.forPayload({ executable: 'bin', library: 'lib' }, () => cpu);
    const stem = `windshare-desktop-${macosRelease.version}-darwin-${arch}`;
    assert.equal(archiveName, stem + '.tar.gz');
    const options = { channel: 'release', profile: 'release', env: release };
    for (const distribution of ['notarized', 'unnotarized']) {
      const image = resolveMacosDiskImagePlan(options, distribution, [archiveName]);
      assert.equal(image.archiveName, archiveName);
      const expected = macosRelease.images.find(entry => entry.arch === arch && entry.distribution === distribution);
      assert.equal(image.imageName, expected.filename);
      assert.equal(image.checksumManifestName, null);
    }
    assert.throws(() => resolveMacosDiskImagePlan(options), /distribution/u);
    assert.equal(macosConfig.appIdentity.bundleVersion, '1.2.3');
    assert.equal(macosConfig.appIdentity.appName, 'WindShare.app');
  }
  assert.throws(() => plan('x64', { ...release, WINDSHARE_PACKAGE_VERSION: '1.2.4' }), /Conflicting/u);
  assert.throws(() => plan('arm64', { ...release, WINDSHARE_RELEASE_VERSION: 'v1.02.3' }), /canonical/u);
  assert.throws(() => plan('arm64', release, 'debug'), /release.*profile/u);
  assert.throws(() => plan('arm64', { WINDSHARE_RELEASE_VERSION: 'v1.2.3' }), /INSTALL_CHANNEL/u);
});

test('macOS packaging rejects mismatched, unsupported and multi-CPU payloads', () => {
  const { macosConfig } = plan('arm64');
  for (const [bin, lib] of [['arm64', 'x86_64'], ['i386', 'i386'], ['x86_64 arm64', 'x86_64 arm64']]) {
    const inspect = (command, args) => {
      assert.equal(command, 'lipo');
      return args[1] === 'bin' ? bin : lib;
    };
    assert.throws(() => macosConfig.forPayload({ executable: 'bin', library: 'lib' }, inspect), /single-architecture/u);
  }
});

test('DMG assembly selects exactly one matching archive independently of the Node CPU', () => {
  const options = { channel: 'release', profile: 'release', env: release };
  const choose = files => resolveMacosDiskImagePlan(options, 'unnotarized', files);
  const intel = 'windshare-desktop-v1.2.3-darwin-amd64.tar.gz';
  const arm = 'windshare-desktop-v1.2.3-darwin-arm64.tar.gz';
  assert.throws(() => choose([]), /exactly one archive/u);
  assert.throws(() => choose([intel, arm]), /exactly one archive/u);
  assert.equal(choose([intel, arm.replace('1.2.3', '1.2.2')]).arch, 'amd64');
});

function inspectArchive(image, archived, cpu = 'arm64') {
  const plist = {
    CFBundleIdentifier: archived.bundleId,
    CFBundleVersion: archived.bundleVersion,
    CFBundleShortVersionString: archived.version,
  };
  return verifyArchiveBundle(archived.appName, image, (command, args) => {
    if (command === 'lipo') return cpu;
    if (command === 'plutil') return plist[args[1]];
    assert.equal(command, 'codesign');
  });
}

test('a valid archive checksum cannot substitute for the extracted app CPU or release identity', () => {
  const archiveName = 'windshare-desktop-v1.2.3-darwin-arm64.tar.gz';
  const options = { channel: 'release', profile: 'release', env: release };
  const image = resolveMacosDiskImagePlan(options, 'notarized', [archiveName]);
  const archived = plan('arm64').macosConfig.appIdentity;
  assert.throws(() => inspectArchive(image, archived, 'x86_64'), /amd64 payload/u);
  assert.throws(() => inspectArchive(image, { ...archived, bundleId: 'wrong' }), /CFBundleIdentifier/u);
  assert.throws(() => inspectArchive(image, { ...archived, bundleVersion: '1.2.2' }), /CFBundleVersion/u);
  assert.throws(() => inspectArchive(image, { ...archived, version: '1.2.2' }), /CFBundleShortVersionString/u);
  assert.equal(inspectArchive(image, archived).arch, 'arm64');
});

test('repackaging an automatic development build keeps its original version across days', t => {
  const clock = t.mock.method(Date, 'now', () => Date.UTC(2026, 0, 2, 0, 0, 4));
  const { appIdentity, forPayload } = plan('arm64', {}, 'debug').macosConfig;
  const { archiveName } = forPayload({}, () => 'arm64');
  assert.equal(appIdentity.bundleVersion, '0.1.1.2');
  assert.equal(appIdentity.version, '0.1.1');
  clock.mock.mockImplementation(() => Date.UTC(2026, 0, 3));
  const options = { profile: 'debug', env: {} };
  const logs = [];
  t.mock.method(console, 'log', line => logs.push(JSON.parse(line)));
  for (const mode of ['unnotarized', 'notarized']) {
    const image = resolveMacosDiskImagePlan(options, mode, [archiveName]);
    assert.equal(image.expectedBundleVersion, null);
    const verified = inspectArchive(image, appIdentity);
    assert.equal(verified.bundleVersion, appIdentity.bundleVersion);
    assert.equal(verified.version, appIdentity.version);
    const signing = mode === 'notarized' ? { identity: 'test', keychain: 'test' } : null;
    createDiskImage({ source, image: image.imageName, id: verified, signing }, () => {});
  }
  const signatures = logs.filter(entry => entry.event === 'macos_bundle_signing');
  assert.deepEqual(signatures.map(entry => entry.version), [appIdentity.bundleVersion]);
});

test('an unpinned development archive still needs internally consistent plist versions', () => {
  const { appIdentity, forPayload } = plan('arm64', { WINDSHARE_PACKAGE_VERSION: '1.2.3.4' }).macosConfig;
  const { archiveName } = forPayload({}, () => 'arm64');
  const image = resolveMacosDiskImagePlan({ profile: 'release', env: {} }, 'unnotarized', [archiveName]);
  assert.equal(inspectArchive(image, appIdentity).bundleVersion, '1.2.3.4');
  for (const bundleVersion of ['', 'v1.2.3', '1.2.3-beta']) {
    assert.throws(() => inspectArchive(image, { ...appIdentity, bundleVersion }), /bundle version/u);
  }
  assert.throws(() => inspectArchive(image, { ...appIdentity, version: '1.2.4' }), /CFBundleShortVersionString/u);
});

test('a requested development build number must match even when the short version and filename agree', () => {
  const env = { WINDSHARE_PACKAGE_VERSION: ' v1.2.3.4 ' };
  const { appIdentity, forPayload } = plan('arm64', env).macosConfig;
  const { archiveName } = forPayload({}, () => 'arm64');
  assert.equal(archiveName, 'windshare-desktop-dev-darwin-arm64-release.tar.gz');
  const image = resolveMacosDiskImagePlan({ profile: 'release', env }, 'unnotarized', [archiveName]);
  assert.equal(inspectArchive(image, appIdentity).bundleVersion, '1.2.3.4');
  assert.throws(() => inspectArchive(image, { ...appIdentity, bundleVersion: '1.2.3.5' }),
    /CFBundleVersion.*1\.2\.3\.4.*1\.2\.3\.5/u);
});

const inputs = {
  MACOS_CERTIFICATE_P12_BASE64: 'Y2VydA==',
  MACOS_CERTIFICATE_PASSWORD: 'fixture',
  MACOS_NOTARY_KEY_BASE64: 'a2V5',
  MACOS_NOTARY_KEY_ID: 'key-id',
  MACOS_NOTARY_ISSUER_ID: 'issuer',
};

test('notarization cannot silently fall back when any or all inputs are missing', () => {
  const empty = Object.fromEntries(Object.keys(inputs).map(name => [name, '']));
  assert.throws(() => takeDistributionCredentials({ ...empty }, 'notarized'), /Incomplete/u);
  assert.throws(() => takeDistributionCredentials({}, 'other'), /distribution/u);
  assert.equal(takeDistributionCredentials(empty, 'unnotarized'), null);
  assert.throws(() => takeDistributionCredentials({ ...inputs }, 'unnotarized'), /Unexpected/u);
  for (const name of Object.keys(inputs)) {
    assert.throws(() => takeDistributionCredentials({ ...inputs, [name]: '' }, 'notarized'), /Incomplete/u);
  }
  const env = { ...inputs, PATH: 'system' };
  assert.equal(takeDistributionCredentials(env, 'notarized').notary.key.toString(), 'key');
  assert.deepEqual(env, { PATH: 'system' });
});

test('completion accepts only the notary credentials and removes them from the environment', () => {
  assert.throws(() => takeNotaryCredentials({ ...inputs }), /Unexpected/u);
  const env = Object.fromEntries(Object.entries(inputs).filter(([name]) => name.startsWith('MACOS_NOTARY_')));
  assert.throws(() => takeNotaryCredentials({ ...env, MACOS_NOTARY_KEY_ID: '' }), /Incomplete/u);
  assert.equal(takeNotaryCredentials(env).key.toString(), 'key');
  assert.deepEqual(env, {});
});

const source = 'volume';
const id = plan('arm64').macosConfig.appIdentity;

test('unnotarized images preserve the app signature and verify without contacting Apple', async t => {
  const work = await mkdtemp(join(tmpdir(), 'windshare-unsigned-test-'));
  t.after(() => rm(work, { recursive: true, force: true }));
  const options = { channel: 'release', profile: 'release', env: release };
  const dmg = resolveMacosDiskImagePlan(options, 'unnotarized', ['windshare-desktop-v1.2.3-darwin-arm64.tar.gz']);
  const image = join(work, dmg.imageName);
  const tools = [];
  const run = (command, args) => tools.push([command, args[0]]);
  createDiskImage({ source, image, id, signing: null }, run);
  await writeFile(image, 'unsigned');
  await finalizeDiskImage({ plan: dmg, image, outputDir: join(work, 'out') }, run);
  assert.deepEqual(tools, [['hdiutil', 'create'], ['hdiutil', 'verify']]);
});

test('sign inside out and remove the keychain before submission, even if signing fails', async t => {
  const work = await mkdtemp(join(tmpdir(), 'windshare-signing-test-'));
  t.after(() => rm(work, { recursive: true, force: true }));
  const credentials = takeDistributionCredentials({ ...inputs }, 'notarized');
  const image = 'windshare.dmg';
  for (const fail of [false, true]) {
    const events = [];
    const run = (command, args) => {
      if (args[0] === 'find-identity') return `1) ${'A'.repeat(40)} "Developer ID Application: Example"`;
      if (command === 'codesign' && args.includes('--sign')) {
        assert.ok(args.includes('--timestamp'));
        if (args.at(-1) !== image) assert.ok(args.includes('runtime'));
        events.push(args.at(-1));
        if (fail && args.at(-1) === image) throw new Error('sign disk image failed');
      }
      if (command === 'hdiutil' || args[0] === 'delete-keychain') events.push(args[0]);
      assert.notEqual(command, 'xcrun');
    };
    const result = withDistributionSigning(work, credentials, signing =>
      createDiskImage({ source, image, id, signing }, run), run);
    if (fail) await assert.rejects(result, /sign disk image failed/u);
    else await result;
    assert.deepEqual(events, [
      join(source, id.appName, 'Contents', 'Frameworks', 'libwindshare_host.dylib'),
      join(source, id.appName), 'create', image, 'delete-keychain',
    ]);
  }
});

test('local retries resume the original submission and preserve the in-place input manifest', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'windshare-local-notary-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const env = { WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: 'SHA256SUMS' };
  const { archiveName } = plan('arm64', env).macosConfig.forPayload({}, () => 'arm64');
  const imagePlan = resolveMacosDiskImagePlan({ profile: 'release', env }, 'notarized', [archiveName]);
  const archive = join(dir, archiveName);
  async function build(content) {
    await writeFile(archive, content);
    await writeArtifactChecksums(dir, imagePlan.checksumManifestName, [
      { filename: archiveName, hash: await sha256File(archive) },
    ]);
  }
  const id = 'a8cb0765-026e-4bbc-b601-4779ca53153e';
  const events = [];
  let waitAttempts = 0;
  const tools = {
    async prepare(plan, input, work) {
      events.push('sign');
      const image = join(work, plan.imageName);
      await writeFile(image, 'signed');
      return image;
    },
    run(command, args) {
      if (args[0] === 'notarytool') {
        events.push(args[1]);
        if (args[1] === 'submit') return JSON.stringify({ id });
        assert.equal(args[2], id);
        if (++waitAttempts === 1) throw Object.assign(new Error('timeout'), { code: 124 });
        return JSON.stringify({ id, status: 'Accepted' });
      }
      if (args[1] === 'staple') appendFileSync(args[2], '+ticket');
    },
  };
  const run = (credentials = { ...inputs }) => packageDiskImage(imagePlan, dir, dir, credentials, tools);
  await build('original');
  await assert.rejects(run(), /timed out/u);
  const checkpoint = join(dir, '.' + imagePlan.imageName + '.notary');
  assert.deepEqual((await readdir(checkpoint)).sort(), ['submission.json', imagePlan.imageName]);
  assert.equal(await readFile(join(checkpoint, imagePlan.imageName), 'utf8'), 'signed');
  await assert.rejects(readFile(join(dir, imagePlan.imageName)), { code: 'ENOENT' });

  await build('changed under the same name');
  await assert.rejects(run(), /mismatch: archiveSha256/u);
  await build('original');
  const apiOnly = Object.fromEntries(Object.entries(inputs).filter(([name]) => name.startsWith('MACOS_NOTARY_')));
  await run(apiOnly);
  assert.deepEqual(events, ['sign', 'submit', 'wait', 'wait']);
  assert.deepEqual(apiOnly, {});
  await assert.rejects(readdir(checkpoint), { code: 'ENOENT' });
  const final = join(dir, imagePlan.imageName);
  assert.equal(await readFile(final, 'utf8'), 'signed+ticket');
  await verifyArtifactChecksum(archive, imagePlan.checksumManifestName);
  await verifyArtifactChecksum(final, imagePlan.checksumManifestName);
});
