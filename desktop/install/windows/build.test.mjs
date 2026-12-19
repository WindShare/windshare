import assert from 'node:assert/strict';
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import test from 'node:test';
import { resolveWindowsSdk } from './build/sdk.mjs';
import { windowsPayloadArchitecture } from './build/target.mjs';
import { resolveWindowsPackagingPlan } from './plan.mjs';

async function workspace(t) {
  const root = await mkdtemp(join(tmpdir(), 'windshare-windows-build-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  return root;
}

test('SDK selection requires the complete toolset for this build, respecting the preferred version', async t => {
  const root = await workspace(t);
  const env = { WindowsSdkDir: '  ' + root + '/  ' };
  const classic = resolveWindowsPackagingPlan();
  const signed = { signingThumbprint: 'ab'.repeat(20) };
  const sparse = { registrationMode: 'sparse-msix' };
  const signedSparse = resolveWindowsPackagingPlan({ ...sparse, ...signed, publisher: 'CN=WindShare' });
  async function stage(version, arch, extra = []) {
    const dir = join(root, 'bin', version, arch);
    await mkdir(dir, { recursive: true });
    for (const tool of ['rc', 'mt', ...extra]) await writeFile(join(dir, tool + '.exe'), '');
    return dir;
  }
  const latest = await stage('10.0.26100.0', 'x64');
  const arm = await stage('10.0.26100.0', 'arm64');
  const old = await stage('10.0.9999.0', 'x64', ['makepri', 'signtool']);
  const resolve = (plan, host = 'x64') => resolveWindowsSdk(plan, env, host).directory;

  assert.equal(resolve(classic), latest);
  assert.equal(resolve(classic, 'arm64'), arm);
  assert.equal(resolve(resolveWindowsPackagingPlan(signed)), old);
  assert.equal(resolve(resolveWindowsPackagingPlan(sparse)), old);
  assert.throws(() => resolve(signedSparse), /missing makeappx\.exe/u);
  await writeFile(join(old, 'makeappx.exe'), '');
  assert.equal(resolve(signedSparse, 'arm64'), old);
  env.WindowsSDKVersion = '10.0.9999.0\\';
  assert.equal(resolve(classic), old);
  env.WindowsSDKVersion = '10.0.26100.0';
  assert.equal(resolve(signedSparse), old);
});

test('the installer follows the compiled target and refuses mixed or unsupported PE artifacts', async t => {
  const root = await workspace(t);
  const artifacts = {
    executable: join(root, 'windshare.exe'), probe: join(root, 'windshare-probe.exe'),
    runtime: join(root, 'windshare_desktop.dll'),
    shell: join(root, 'windshare_shell.dll'), library: join(root, 'windshare_host.dll'),
  };
  async function stage(path, machine) {
    const image = Buffer.alloc(256);
    image.write('MZ');
    image.writeUInt32LE(128, 60);
    image.write('PE', 128);
    image.writeUInt16LE(machine, 132);
    await writeFile(path, image);
  }
  for (const [machine, expected] of [[0x8664, 'x64'], [0xaa64, 'arm64']]) {
    for (const path of Object.values(artifacts)) await stage(path, machine);
    assert.equal(await windowsPayloadArchitecture(artifacts), expected);
  }
  await stage(artifacts.runtime, 0x8664);
  await assert.rejects(windowsPayloadArchitecture(artifacts), /mismatch.*windshare_desktop\.dll=x64/u);
  await stage(artifacts.runtime, 0xaa64);
  await stage(artifacts.shell, 0x8664);
  await assert.rejects(windowsPayloadArchitecture(artifacts), /mismatch.*windshare_shell\.dll=x64/u);
  await stage(artifacts.shell, 0x014c);
  await assert.rejects(windowsPayloadArchitecture(artifacts), /Unsupported Windows PE machine/u);
  await writeFile(artifacts.shell, 'MZ');
  await assert.rejects(windowsPayloadArchitecture(artifacts), /Invalid Windows PE header/u);
});
