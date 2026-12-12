import { existsSync, readdirSync } from 'node:fs';
import { mkdtemp, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { renderInnoScript } from './inno.mjs';
import { windowsInstallerFilename } from './plan.mjs';

const WINDOWS_SDK_VERSION_PATTERN = /^(\d+)\.(\d+)\.(\d+)\.(\d+)$/u;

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

export function selectNewestSdkTool(sdkRoot, toolName, hostArch = process.arch) {
  if (!sdkRoot || !existsSync(sdkRoot)) return null;
  const preferredArch = hostArch === 'arm64' ? 'arm64' : 'x64';
  const archCandidates = preferredArch === 'arm64' ? ['arm64', 'x64'] : ['x64'];
  const versions = [];
  for (const entry of readdirSync(sdkRoot, { withFileTypes: true })) {
    if (!entry.isDirectory()) continue;
    const match = WINDOWS_SDK_VERSION_PATTERN.exec(entry.name);
    if (!match) continue;
    const tuple = match.slice(1).map(Number);
    for (const arch of archCandidates) {
      const candidate = join(sdkRoot, entry.name, arch, toolName);
      if (existsSync(candidate)) {
        versions.push({ tuple, candidate });
        break;
      }
    }
  }
  versions.sort((left, right) => {
    for (let i = 0; i < 4; i += 1) {
      if (left.tuple[i] !== right.tuple[i]) return right.tuple[i] - left.tuple[i];
    }
    return 0;
  });
  return versions[0]?.candidate ?? null;
}

function findSignTool(env = process.env) {
  const roots = [
    env.WindowsSdkDir ? join(env.WindowsSdkDir, 'bin') : null,
    env['ProgramFiles(x86)'] ? join(env['ProgramFiles(x86)'], 'Windows Kits', '10', 'bin') : null,
  ].filter(Boolean);
  for (const sdkRoot of roots) {
    const found = selectNewestSdkTool(sdkRoot, 'signtool.exe');
    if (found) return found;
  }
  return 'signtool.exe';
}

export async function buildWindowsInstaller({
  staging,
  outputDir,
  config,
  releaseVersion = null,
  displayVersion,
  profile = 'release',
  signingThumbprint = null,
  isccPath = null,
}) {
  const compiler = isccPath ?? findInnoCompiler();
  if (!compiler) {
    throw new Error('Inno Setup compiler (ISCC.exe) is required to build the Windows installer');
  }
  const filename = windowsInstallerFilename({
    releaseVersion,
    goArch: config.goArch,
    profile,
    channel: config.channel,
    registrationMode: config.registrationMode,
  });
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
    const compile = spawnSync(compiler, ['/Q', scriptPath], { stdio: 'inherit' });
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
    const signTool = findSignTool();
    const sign = spawnSync(signTool, [
      'sign', '/fd', 'SHA256', '/sha1', signingThumbprint, '/s', 'My', installerPath,
    ], { stdio: 'inherit' });
    if (sign.error || sign.status !== 0) {
      throw sign.error ?? new Error(`signtool.exe failed signing ${filename} (exit ${sign.status})`);
    }
  }

  return { installerPath, filename };
}
