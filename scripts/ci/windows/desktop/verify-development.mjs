import '../../../../desktop/node-runtime.mjs';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { readdir, unlink } from 'node:fs/promises';
import { join } from 'node:path';
import { verifySingleArtifactManifest, writeArtifactChecksums } from '../../../../desktop/install/checksums.mjs';

const manifest = 'SHA256SUMS-desktop-windows-amd64';
const sparseManifest = manifest + '-sparse-msix';
const installers = [
  { filename: 'windshare-desktop-windows-amd64-debug.exe', checksum: manifest },
  { filename: 'windshare-desktop-windows-amd64-debug-sparse-msix.exe', checksum: sparseManifest },
];
const pwsh = ['pwsh', '-NoProfile', '-NonInteractive', '-File'];

async function runProcess(operation, [command, ...args], env) {
  console.log(JSON.stringify({ event: 'windows_check_started', operation }));
  const started = performance.now();
  function finish(outcome) {
    console.log(JSON.stringify({
      event: 'windows_check_finished', operation, duration_ms: Math.round(performance.now() - started), ...outcome,
    }));
  }
  let code, signal;
  try {
    const child = spawn(command, args, {
      env: { ...process.env, ...env }, stdio: 'inherit', windowsHide: true,
    });
    [code, signal] = await once(child, 'close');
  } catch (error) {
    finish({ error: error.message });
    throw error;
  }
  finish({ code, signal });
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

  // An explicit upload list hides stray executables, even if no manifest mentions them.
  const files = (await readdir(directory, { withFileTypes: true }))
    .filter(file => file.isFile() && /\.exe$/iu.test(file.name))
    .map(file => file.name);
  if (files.length !== installers.length || installers.some(({ filename }) => !files.includes(filename))) {
    throw new Error(`Unexpected Windows installers in ${directory}: ${files.join(', ') || '(none)'}`);
  }

  // Classic reads its original manifest until uninstall. Verify both independent
  // builds before replacing that manifest with the published pair.
  const entries = await Promise.all(installers.map(({ filename, checksum }) =>
    verifySingleArtifactManifest(join(directory, filename), checksum)));
  await writeArtifactChecksums(directory, manifest, entries);
  await unlink(join(directory, sparseManifest));
}

if (import.meta.main) await verifyDevelopmentInstallers('dist/desktop');
