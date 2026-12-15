import '../../../../desktop/node-runtime.mjs';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { unlink } from 'node:fs/promises';
import { join } from 'node:path';
import { verifyArtifactChecksum, writeArtifactChecksums } from '../../../../desktop/install/checksums.mjs';

const manifest = 'SHA256SUMS-desktop-windows-amd64';
const sparseManifest = manifest + '-sparse-msix';
const classic = 'windshare-desktop-windows-amd64-debug.exe';
const sparse = 'windshare-desktop-windows-amd64-debug-sparse-msix.exe';
const pwsh = ['pwsh', '-NoProfile', '-NonInteractive', '-File'];

async function runProcess(operation, [command, ...args], env) {
  console.log(JSON.stringify({ event: 'windows_check_started', operation }));
  const child = spawn(command, args, {
    env: { ...process.env, ...env }, stdio: 'inherit', windowsHide: true,
  });
  const [code, signal] = await once(child, 'close');
  console.log(JSON.stringify({ event: 'windows_check_finished', operation, code, signal }));
  if (code !== 0) throw new Error(`${operation} failed (${signal ?? code})`);
}

export async function verifyDevelopmentInstallers(directory, run = runProcess) {
  async function packageSparseAndTestSigning() {
    // Keep builds serial because they share Cargo outputs. The signing fixtures
    // use private AppIds, so they can run alongside the Classic install.
    await run('package_sparse', [process.execPath, 'desktop/package.mjs', 'debug'], {
      WINDSHARE_DESKTOP_OUT: directory,
      WINDSHARE_WINDOWS_REGISTRATION_MODE: 'sparse-msix',
      WINDSHARE_DESKTOP_CHECKSUM_MANIFEST: sparseManifest,
    });
    await run('verify_signing', [...pwsh, 'scripts/ci/windows/desktop/test-signed-installers.ps1']);
  }

  // Always let Classic finish its uninstall, even if a packaging tool fails.
  const checks = await Promise.allSettled([
    run('smoke_classic', [...pwsh, 'scripts/ci/windows/smoke-desktop-installer.ps1',
      '-AssetsDir', directory, '-Channel', 'development', '-RegistrationMode', 'classic',
      '-Profile', 'debug', '-Arch', 'amd64']),
    packageSparseAndTestSigning(),
  ]);
  const errors = checks.filter(check => check.status === 'rejected').map(check => check.reason);
  if (errors.length) throw new AggregateError(errors, 'Windows installer checks failed');

  // The smoke test reads the original Classic manifest. Replace it only after
  // both builds have been checked against their own recorded hashes.
  const entries = await Promise.all([
    verifyArtifactChecksum(join(directory, classic), manifest),
    verifyArtifactChecksum(join(directory, sparse), sparseManifest),
  ]);
  await writeArtifactChecksums(directory, manifest, entries);
  await unlink(join(directory, sparseManifest));
}

if (import.meta.main) await verifyDevelopmentInstallers('dist/desktop');
