import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { chmod, mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { stageLicenses } from '../licenses.mjs';
import { buildDebPackage, hasDpkgDeb } from './build-deb.mjs';
import { LINUX_ICON_SIZES, linuxIdentity, stageLinuxInstaller } from './entries.mjs';
import { resolveLinuxPackagingPlan } from './plan.mjs';

test('Linux packaging plan normalizes stamped releases, local channels, and artifact filenames', () => {
  const stampedAmd64 = resolveLinuxPackagingPlan({
    channel: 'release',
    profile: 'release',
    releaseVersion: 'v0.4.1',
    architecture: 'x64',
    includeArchive: true,
    hasDpkgDeb: true,
    hasDpkgShlibDeps: true,
  });
  assert.equal(stampedAmd64.releaseVersion, 'v0.4.1');
  assert.equal(stampedAmd64.identity.version, '0.4.1');
  assert.equal(stampedAmd64.identity.debArchitecture, 'amd64');
  assert.equal(stampedAmd64.archiveFilename, 'windshare-desktop-v0.4.1-linux-amd64.tar.gz');
  assert.equal(stampedAmd64.debFilename, 'windshare-desktop-v0.4.1-linux-amd64.deb');
  assert.equal(stampedAmd64.requireShlibDeps, true);

  const matchingBothVersions = resolveLinuxPackagingPlan({
    channel: 'release',
    profile: 'release',
    releaseVersion: 'v0.4.1',
    packageVersion: '0.4.1',
    architecture: 'arm64',
    includeArchive: true,
    hasDpkgDeb: true,
    hasDpkgShlibDeps: true,
  });
  assert.equal(matchingBothVersions.archiveFilename, 'windshare-desktop-v0.4.1-linux-arm64.tar.gz');
  assert.equal(matchingBothVersions.debFilename, 'windshare-desktop-v0.4.1-linux-arm64.deb');

  const devDebug = resolveLinuxPackagingPlan({
    channel: 'development',
    profile: 'debug',
    architecture: 'x64',
    includeArchive: true,
    hasDpkgDeb: true,
  });
  assert.equal(devDebug.releaseVersion, null);
  assert.equal(devDebug.explicitVersion, false);
  assert.equal(devDebug.archiveFilename, 'windshare-desktop-dev-linux-amd64-debug.tar.gz');
  assert.equal(devDebug.debFilename, 'windshare-desktop-dev-linux-amd64-debug.deb');
  assert.equal(devDebug.requireShlibDeps, false);

  const localRelease = resolveLinuxPackagingPlan({
    channel: 'release',
    profile: 'release',
    packageVersion: '1.2.3',
    architecture: 'x64',
    includeArchive: true,
    hasDpkgDeb: true,
  });
  assert.equal(localRelease.archiveFilename, 'windshare-desktop-v1.2.3-linux-amd64.tar.gz');
  assert.equal(localRelease.debFilename, 'windshare-desktop-v1.2.3-linux-amd64.deb');
  assert.equal(localRelease.requireShlibDeps, false);

  const localReleaseDebug = resolveLinuxPackagingPlan({
    channel: 'release',
    profile: 'debug',
    packageVersion: '1.2.3~rc1',
    architecture: 'x64',
    includeArchive: true,
    hasDpkgDeb: true,
  });
  assert.equal(localReleaseDebug.archiveFilename, 'windshare-desktop-v1.2.3~rc1-linux-amd64-debug.tar.gz');
  assert.equal(localReleaseDebug.debFilename, 'windshare-desktop-v1.2.3~rc1-linux-amd64-debug.deb');
  assert.equal(localReleaseDebug.requireShlibDeps, false);

  for (const [input, pattern] of [
    [{ channel: 'staging' }, /Unknown installation channel/u],
    [{ profile: 'opt' }, /Unsupported desktop profile/u],
    [{ channel: 'development', profile: 'release', releaseVersion: 'v1.0.0', hasDpkgDeb: true, hasDpkgShlibDeps: true }, /WINDSHARE_INSTALL_CHANNEL="release"/u],
    [{ channel: 'release', profile: 'debug', releaseVersion: 'v1.0.0', hasDpkgDeb: true, hasDpkgShlibDeps: true }, /requires the "release" profile/u],
    [{ channel: 'release', profile: 'release', releaseVersion: '1.0.0', hasDpkgDeb: true, hasDpkgShlibDeps: true }, /expected canonical vX\.Y\.Z/u],
    [{ channel: 'release', profile: 'release', releaseVersion: 'v01.0.0', hasDpkgDeb: true, hasDpkgShlibDeps: true }, /expected canonical vX\.Y\.Z/u],
    [{ channel: 'release', profile: 'release', releaseVersion: 'v1.0.0', packageVersion: '1.0.1', hasDpkgDeb: true, hasDpkgShlibDeps: true }, /Conflicting WINDSHARE_PACKAGE_VERSION/u],
    [{ channel: 'release', profile: 'release', releaseVersion: 'v1.0.0', hasDpkgDeb: false, hasDpkgShlibDeps: true }, /dpkg-deb is required/u],
    [{ channel: 'release', profile: 'release', releaseVersion: 'v1.0.0', hasDpkgDeb: true, hasDpkgShlibDeps: false }, /dpkg-shlibdeps is required/u],
    [{ channel: 'release', profile: 'release', hasDpkgDeb: true }, /explicit package version/u],
    [{ channel: 'development', profile: 'release', includeArchive: false, hasDpkgDeb: false }, /no enabled outputs/u],
  ]) {
    assert.throws(() => resolveLinuxPackagingPlan(input), pattern);
  }
});

test('buildDebPackage validates custom filenames, enforces shlibdeps for stamped releases, and writes Installed-Size', async t => {
  const id = linuxIdentity({ channel: 'release', version: '0.4.1', architecture: 'x64' });
  const root = await mkdtemp(join(tmpdir(), 'windshare-deb-plan-'));
  t.after(() => rm(root, { recursive: true, force: true }));

  const staging = join(root, 'staging');
  await stageLinuxInstaller(staging, id);
  await stageLicenses(staging);
  for (const file of ['windshare', 'libwindshare_host.so', 'libwindshare_shell.so', 'README.txt']) {
    await writeFile(join(staging, file), `fixture:${file}\n`);
  }
  for (const size of LINUX_ICON_SIZES) {
    const dir = join(staging, 'icons', 'hicolor', size, 'apps');
    await mkdir(dir, { recursive: true });
    await writeFile(join(dir, `${id.appId}.png`), `png:${size}`);
    await chmod(join(dir, `${id.appId}.png`), 0o644);
  }
  const scalable = join(staging, 'icons', 'hicolor', 'scalable', 'apps');
  await mkdir(scalable, { recursive: true });
  await writeFile(join(scalable, `${id.appId}.svg`), '<svg/>');

  await assert.rejects(
    () => buildDebPackage({ staging, outputDir: root, id, filename: '../escape.deb' }),
    /Invalid Debian package filename/u,
  );
  await assert.rejects(
    () => buildDebPackage({ staging, outputDir: root, id, filename: 'windshare-desktop.tar.gz' }),
    /Invalid Debian package filename/u,
  );

  await assert.rejects(
    () => buildDebPackage({
      staging,
      outputDir: root,
      id,
      filename: 'windshare-desktop-v0.4.1-linux-amd64.deb',
      requireShlibDeps: true,
      runShlibDeps: () => ({ status: 2, stdout: '', stderr: 'dpkg-shlibdeps: error: missing symbols' }),
    }),
    /dpkg-shlibdeps is required.*missing symbols/u,
  );

  // Verify Debian tilde pre-release filenames pass filename validation and reach packaging.
  const preReleasePlan = resolveLinuxPackagingPlan({
    channel: 'release',
    profile: 'debug',
    packageVersion: '1.2.3~rc1',
    architecture: 'x64',
    includeArchive: false,
    hasDpkgDeb: true,
  });
  await assert.rejects(
    () => buildDebPackage({
      staging,
      outputDir: root,
      id: preReleasePlan.identity,
      filename: preReleasePlan.debFilename,
      requireShlibDeps: true,
      runShlibDeps: () => ({ status: 1, stdout: '', stderr: 'reached-shlibdeps' }),
    }),
    /dpkg-shlibdeps is required.*reached-shlibdeps/u,
  );

  // Verify non-strict shlibdeps fallback emits diagnostic reason context.
  const loggedEvents = [];
  const originalLog = console.log;
  console.log = (...args) => loggedEvents.push(args.join(' '));
  try {
    const fallbackOut = join(root, 'fallback-out');
    await mkdir(fallbackOut, { recursive: true });
    const runFallback = () => buildDebPackage({
      staging,
      outputDir: fallbackOut,
      id,
      filename: 'windshare-desktop-v0.4.1-linux-amd64.deb',
      requireShlibDeps: false,
      runShlibDeps: () => ({ status: 2, stdout: '', stderr: 'dpkg-shlibdeps: missing shlibs' }),
    });
    if (process.platform === 'linux' && hasDpkgDeb()) {
      await runFallback();
    } else {
      await assert.rejects(runFallback);
    }
  } finally {
    console.log = originalLog;
  }
  const fallbackEvent = loggedEvents
    .map(line => {
      try { return JSON.parse(line); } catch { return null; }
    })
    .find(entry => entry?.event === 'linux_deb_depends_resolved' && entry.source === 'fallback');
  assert.ok(fallbackEvent, 'expected fallback linux_deb_depends_resolved log entry');
  assert.match(fallbackEvent.reason, /exit 2.*missing shlibs/u);

  if (process.platform !== 'linux' || !hasDpkgDeb()) {
    return;
  }

  const outDir = join(root, 'out');
  await mkdir(outDir, { recursive: true });
  const debPath = await buildDebPackage({
    staging,
    outputDir: outDir,
    id,
    filename: 'windshare-desktop-v0.4.1-linux-amd64.deb',
    requireShlibDeps: true,
    runShlibDeps: () => ({ status: 0, stdout: 'shlibs:Depends=libc6 (>= 2.35), libxcb1\n', stderr: '' }),
  });
  assert.equal(debPath, join(outDir, 'windshare-desktop-v0.4.1-linux-amd64.deb'));
  assert.equal(execFileSync('dpkg-deb', ['-f', debPath, 'Package'], { encoding: 'utf8' }).trim(), 'windshare-desktop');
  assert.equal(execFileSync('dpkg-deb', ['-f', debPath, 'Version'], { encoding: 'utf8' }).trim(), '0.4.1');
  assert.equal(execFileSync('dpkg-deb', ['-f', debPath, 'Architecture'], { encoding: 'utf8' }).trim(), 'amd64');
  assert.equal(
    execFileSync('dpkg-deb', ['-f', debPath, 'Depends'], { encoding: 'utf8' }).trim(),
    'libc6 (>= 2.35), libxcb1, libvulkan1',
  );
  const installedSize = Number(execFileSync('dpkg-deb', ['-f', debPath, 'Installed-Size'], { encoding: 'utf8' }).trim());
  assert.ok(Number.isInteger(installedSize) && installedSize >= 1, `unexpected Installed-Size: ${installedSize}`);

  const preReleaseDeb = await buildDebPackage({
    staging,
    outputDir: outDir,
    id: preReleasePlan.identity,
    filename: preReleasePlan.debFilename,
    runShlibDeps: () => ({ status: 0, stdout: 'shlibs:Depends=libc6 (>= 2.35)\n', stderr: '' }),
  });
  assert.equal(preReleaseDeb, join(outDir, 'windshare-desktop-v1.2.3~rc1-linux-amd64-debug.deb'));
  assert.equal(execFileSync('dpkg-deb', ['-f', preReleaseDeb, 'Version'], { encoding: 'utf8' }).trim(), '1.2.3~rc1');
});
