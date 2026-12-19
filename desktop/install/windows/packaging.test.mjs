import assert from 'node:assert/strict';
import { existsSync } from 'node:fs';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { packagedAppUserModelId, writeWindowsManifests } from './metadata.mjs';
import { resolveWindowsPackagingPlan } from './plan.mjs';

test('sparse shortcut IDs match the Windows package family and manifest application', () => {
  // Windows Calculator provides a known publisher ID independent of our encoder.
  assert.equal(packagedAppUserModelId({
    name: 'Microsoft.WindowsCalculator',
    publisher: 'CN=Microsoft Corporation, O=Microsoft Corporation, L=Redmond, S=Washington, C=US',
    applicationId: 'App',
  }), 'Microsoft.WindowsCalculator_8wekyb3d8bbwe!App');
});

const signed = {
  signingThumbprint: 'ab'.repeat(20), publisher: 'CN=Official Publisher', timestampUrl: 'https://tsa.example.com/',
};
const sparse = { registrationMode: 'sparse-msix' };
const official = { channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2' };

function metadata(options, arch = 'x64') {
  return resolveWindowsPackagingPlan(options).forTarget(arch).config;
}

test('development and release installations have distinct identities', async () => {
  const development = metadata(sparse);
  const signedDevelopment = metadata({ ...sparse, ...signed });
  const devDefault = metadata({});
  const release = metadata({ ...official, ...sparse, ...signed });
  const classicRelease = metadata(official);
  assert.equal(devDefault.payloadKind, 'classic');
  assert.equal(devDefault.publisher, null);
  assert.equal(development.payloadKind, 'manifest');
  assert.equal(signedDevelopment.payloadKind, 'msix');
  assert.equal(signedDevelopment.publisher, signed.publisher);
  assert.equal(release.payloadKind, 'msix');
  assert.equal(classicRelease.payloadKind, 'classic');
  assert.equal(classicRelease.publisher, null);
  assert.equal('signing' in release, false);
  assert.ok(!JSON.stringify(release).includes(signed.signingThumbprint));
  assert.ok(!JSON.stringify(release).includes(signed.timestampUrl));
  for (const key of ['name', 'clsid', 'publisher', 'verbKey', 'innoAppId']) {
    assert.notEqual(development[key], release[key], key);
  }
  assert.equal(release.installSubdir, 'WindShare Desktop');
  assert.equal(development.installSubdir, 'WindShare Desktop Dev');
  assert.equal(classicRelease.clsid, release.clsid);
  assert.equal(classicRelease.innoAppId, release.innoAppId);
  assert.throws(() => metadata({}, 'ia32'), /architecture/u);

  const stage = await mkdtemp(join(tmpdir(), 'windshare-win-identity-'));
  try {
    const classicDir = join(stage, 'classic');
    await writeWindowsManifests(classicDir, classicRelease);
    assert.equal(existsSync(join(classicDir, 'AppxManifest.xml')), false);
    assert.equal(await readFile(join(classicDir, 'desktop.id'), 'ascii'), release.innoAppId);
    const classicManifest = await readFile(join(classicDir, 'windshare.manifest'), 'utf8');
    assert.doesNotMatch(classicManifest, /<msix\b/u);
    assert.match(classicManifest, /<longPathAware[^>]*>true<\/longPathAware>/u);

    const signedDir = join(stage, 'signed');
    await writeWindowsManifests(signedDir, release);
    const signedAppx = await readFile(join(signedDir, 'AppxManifest.xml'), 'utf8');
    assert.match(signedAppx, /<DisplayName>WindShare<\/DisplayName>/u);
    assert.match(signedAppx, /<uap:VisualElements\s+AppListEntry="none"\s+DisplayName="WindShare"\s+Description="WindShare"/u);
    assert.match(signedAppx, /<com:SurrogateServer DisplayName="WindShare">/u);
    const signedManifest = await readFile(join(signedDir, 'windshare.manifest'), 'utf8');
    assert.match(signedManifest, /<msix\b[^>]*publisher="CN=Official Publisher"/u);

    const devSparseDir = join(stage, 'dev-sparse');
    await writeWindowsManifests(devSparseDir, development);
    assert.equal(await readFile(join(devSparseDir, 'desktop.id'), 'ascii'), development.innoAppId);
    const devAppx = await readFile(join(devSparseDir, 'AppxManifest.xml'), 'utf8');
    assert.match(devAppx, /<DisplayName>WindShare \(Development\)<\/DisplayName>/u);
    assert.match(devAppx, /<uap:VisualElements\s+AppListEntry="none"\s+DisplayName="WindShare \(Development\)"\s+Description="WindShare \(Development\)"/u);
    assert.match(devAppx, /<com:SurrogateServer DisplayName="WindShare \(Development\)">/u);
  } finally {
    await rm(stage, { recursive: true, force: true });
  }
});

test('explicit versions match the Windows resource compiler inputs', async () => {
  const { versions } = JSON.parse(await readFile(new URL('./contract/vectors.json', import.meta.url), 'utf8'));
  for (const { expected, ...options } of versions) {
    const resolve = () => resolveWindowsPackagingPlan({ registrationMode: 'classic', ...options });
    if (expected === null) assert.throws(resolve, JSON.stringify(options));
    else assert.equal(resolve().version, expected);
  }
  assert.equal(resolveWindowsPackagingPlan({}).explicitVersion, false);
  assert.equal(resolveWindowsPackagingPlan(sparse).explicitVersion, false);
  const stamped = resolveWindowsPackagingPlan(official);
  assert.equal(stamped.version, '0.3.2.0');
  assert.equal(stamped.displayVersion, '0.3.2');
  assert.equal(stamped.explicitVersion, true);
  const local = resolveWindowsPackagingPlan({ packageVersion: '0.3.2.1' });
  assert.equal(local.explicitVersion, true);
  assert.equal(local.displayVersion, '0.3.2.1');
});

test('the filename follows the validated channel, tag, profile and payload architecture', () => {
  const localRelease = { channel: 'release', registrationMode: 'classic', packageVersion: '1.2.3.0' };
  for (const [options, arch, name] of [
    [official, 'x64', 'windshare-desktop-v0.3.2-windows-amd64.exe'],
    [{ ...official, ...sparse, ...signed }, 'arm64', 'windshare-desktop-v0.3.2-windows-arm64.exe'],
    [localRelease, 'x64', 'windshare-desktop-release-windows-amd64-release-classic.exe'],
    [{ ...localRelease, profile: 'debug' }, 'x64', 'windshare-desktop-release-windows-amd64-debug-classic.exe'],
    [{ profile: 'debug' }, 'x64', 'windshare-desktop-windows-amd64-debug.exe'],
    [{ ...sparse, profile: 'debug' }, 'x64', 'windshare-desktop-windows-amd64-debug-sparse-msix.exe'],
  ]) {
    const plan = resolveWindowsPackagingPlan(options);
    assert.equal(plan.forTarget(arch).filename, name);
  }
});

test('signing is optional for Classic and required for release Sparse packages', () => {
  for (const options of [{}, official]) {
    const plan = resolveWindowsPackagingPlan({
      ...options, signingThumbprint: signed.signingThumbprint, timestampUrl: signed.timestampUrl,
    });
    assert.equal(plan.payloadKind, 'classic');
    assert.deepEqual(plan.signing, { thumbprint: signed.signingThumbprint, timestampUrl: signed.timestampUrl });
  }
  assert.throws(() => resolveWindowsPackagingPlan({ ...official, profile: 'invalid' }), /profile/u);
  assert.throws(() => resolveWindowsPackagingPlan({ ...official, registrationMode: 'unknown' }), /registration mode/u);
  assert.throws(() => resolveWindowsPackagingPlan({ channel: 'release', registrationMode: 'classic' }), /version/u);
  // Enforce orthogonal channel/registration/release-stamp invariants without silent downgrades.
  for (const [options, pattern] of [
    [{ channel: 'development', releaseVersion: 'v0.3.2' }, /WINDSHARE_INSTALL_CHANNEL="release"/u],
    [{ channel: 'release', profile: 'debug', registrationMode: 'classic', releaseVersion: 'v0.3.2' }, /requires the "release" profile/u],
    [{ channel: 'release', releaseVersion: 'v0.3.2' }, /explicit WINDSHARE_WINDOWS_REGISTRATION_MODE/u],
    [{ channel: 'release', registrationMode: 'sparse-msix', releaseVersion: 'v0.3.2' }, /requires both/u],
    [{ channel: 'release', registrationMode: 'sparse-msix', releaseVersion: 'v0.3.2', signingThumbprint: signed.signingThumbprint }, /requires both/u],
    [{ channel: 'release', registrationMode: 'sparse-msix', releaseVersion: 'v0.3.2', publisher: 'CN=WindShare' }, /requires both/u],
    [{ channel: 'development', registrationMode: 'sparse-msix', signingThumbprint: signed.signingThumbprint }, /requires both/u],
    [{ channel: 'development', registrationMode: 'sparse-msix', publisher: 'CN=WindShare Dev' }, /requires both/u],
    [{ channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2', publisher: 'CN=WindShare' }, /WINDSHARE_PACKAGE_PUBLISHER/u],
    [{ channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2', signingThumbprint: signed.signingThumbprint, publisher: 'CN=WindShare' }, /WINDSHARE_PACKAGE_PUBLISHER/u],
    [{ channel: 'development', registrationMode: 'classic', publisher: 'CN=WindShare Dev' }, /WINDSHARE_PACKAGE_PUBLISHER/u],
    [{ channel: 'release', registrationMode: 'classic', releaseVersion: 'v0.3.2', packageVersion: '9.9.9.0' }, /Conflicting/u],
  ]) {
    assert.throws(() => resolveWindowsPackagingPlan(options), pattern);
  }
});
