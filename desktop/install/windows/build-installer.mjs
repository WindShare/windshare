import { existsSync } from 'node:fs';
import { mkdtemp, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { renderInnoScript } from './inno.mjs';

export function findInnoCompiler(env = process.env) {
  const explicit = env.WINDSHARE_ISCC?.trim();
  if (explicit) {
    if (!existsSync(explicit)) {
      throw new Error(`WINDSHARE_ISCC points to a missing executable: ${explicit}`);
    }
    return explicit;
  }
  const where = spawnSync('where.exe', ['ISCC.exe'], { encoding: 'utf8' });
  if (!where.error && where.status === 0) {
    const first = where.stdout.split(/\r?\n/u).map(line => line.trim()).find(Boolean);
    if (first && existsSync(first)) return first;
  }
  const candidates = [
    env['ProgramFiles(x86)'] ? join(env['ProgramFiles(x86)'], 'Inno Setup 6', 'ISCC.exe') : null,
    env.ProgramFiles ? join(env.ProgramFiles, 'Inno Setup 6', 'ISCC.exe') : null,
    env.LOCALAPPDATA ? join(env.LOCALAPPDATA, 'Programs', 'Inno Setup 6', 'ISCC.exe') : null,
  ].filter(Boolean);
  for (const candidate of candidates) {
    if (existsSync(candidate)) return candidate;
  }
  return null;
}

export async function buildWindowsInstaller({ staging, outputDir, config, filename, plan, sdk, isccPath }) {
  const { profile, signingThumbprint, displayVersion } = plan;
  const outputBaseName = basename(filename, '.exe');
  const compression = profile === 'debug' ? 'lzma2/fast' : 'lzma2';
  const script = renderInnoScript({
    config,
    stagingDir: staging,
    setupIconFile: join(staging, 'windshare-app.ico'),
    outputDir,
    outputBaseName,
    displayVersion,
    compression,
  });

  const workDir = await mkdtemp(join(tmpdir(), 'windshare-inno-'));
  try {
    const scriptPath = join(workDir, 'windshare.iss');
    await writeFile(scriptPath, '\uFEFF' + script, 'utf8');
    const compile = spawnSync(isccPath, ['/Q', scriptPath], { stdio: 'inherit' });
    if (compile.error || compile.status !== 0) {
      throw compile.error ?? new Error(`ISCC.exe failed with exit code ${compile.status}`);
    }
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }

  const installerPath = join(outputDir, filename);
  const info = await stat(installerPath);
  if (!info.isFile() || info.size === 0) {
    throw new Error(`Inno Setup did not produce a valid installer at ${installerPath}`);
  }

  if (signingThumbprint) {
    const signTool = join(sdk.directory, 'signtool.exe');
    const sign = spawnSync(signTool, [
      'sign', '/fd', 'SHA256', '/sha1', signingThumbprint, '/s', 'My', installerPath,
    ], { stdio: 'inherit' });
    if (sign.error || sign.status !== 0) {
      throw sign.error ?? new Error(`signtool.exe failed signing ${filename} (exit ${sign.status})`);
    }
  }

  return { installerPath, filename };
}
