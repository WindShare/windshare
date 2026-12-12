import { readdirSync, statSync } from 'node:fs';
import { join } from 'node:path';

const sdkVersion = /^\d+\.\d+\.\d+\.\d+$/u;

function hostArchitectures(hostArch) {
  if (hostArch === 'x64') return ['x64'];
  if (hostArch === 'arm64') return ['arm64', 'x64'];
  throw new Error('Unsupported Windows SDK host architecture "' + hostArch + '"');
}

function requiredTools({ payloadKind, signingThumbprint }) {
  const tools = ['rc.exe', 'mt.exe'];
  if (payloadKind !== 'classic') tools.push('makepri.exe');
  if (payloadKind === 'msix') tools.push('makeappx.exe');
  if (signingThumbprint) tools.push('signtool.exe');
  return tools;
}

function newestFirst(left, right) {
  const a = left.split('.').map(Number);
  const b = right.split('.').map(Number);
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return b[i] - a[i];
  }
  return 0;
}

function isFile(path) {
  return statSync(path, { throwIfNoEntry: false })?.isFile();
}

// Visual Studio's selected SDK is preferred when complete. Never mix the resource
// compiler, payload tools and installer signer from different SDK installations.
export function resolveWindowsSdk(plan, env = process.env, hostArch = process.arch) {
  const arches = hostArchitectures(hostArch);
  const tools = requiredTools(plan);
  const preferred = env.WindowsSDKVersion?.trim().replace(/[\\/]+$/u, '');
  const roots = new Set([
    env.WindowsSdkDir,
    env['ProgramFiles(x86)'] && join(env['ProgramFiles(x86)'], 'Windows Kits', '10'),
  ].filter(Boolean));
  const candidates = [];
  for (const root of roots) {
    const bin = join(root, 'bin');
    if (!statSync(bin, { throwIfNoEntry: false })?.isDirectory()) continue;
    for (const entry of readdirSync(bin, { withFileTypes: true })) {
      if (entry.isDirectory() && sdkVersion.test(entry.name)) {
        candidates.push({ bin, version: entry.name });
      }
    }
  }
  candidates.sort((a, b) =>
    Number(b.version === preferred) - Number(a.version === preferred) || newestFirst(a.version, b.version));
  const incomplete = [];
  for (const { bin, version } of candidates) {
    for (const arch of arches) {
      const directory = join(bin, version, arch);
      const missing = tools.filter(tool => !isFile(join(directory, tool)));
      if (!missing.length) return { directory, version, arch };
      incomplete.push(directory + ' missing ' + missing.join(', '));
    }
  }
  throw new Error('No complete Windows SDK for ' + plan.payloadKind + ' (' + tools.join(', ') + '). ' +
    (incomplete.join('; ') || 'Set WindowsSdkDir or install the Windows SDK.'));
}
