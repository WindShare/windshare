import './node-runtime.mjs';
import { spawnSync } from 'node:child_process';
import { copyFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';

const MAX_CARGO_OUTPUT_BYTES = 64 * 1024 * 1024;
const WINDOWS_BOOTSTRAP = 'windshare-bootstrap';
const WINDOWS_PROBE = 'windshare-probe';
const PACKAGE_ASSETS = 'package_assets';
const HOST_LIBRARY = {
  win32: 'windshare_host.dll', darwin: 'libwindshare_host.dylib', linux: 'libwindshare_host.so',
};

function nativeArtifacts(messages) {
  const artifacts = messages.filter(message =>
    message.reason === 'compiler-artifact' && !message.profile.test);
  function executableFor(kind, name) {
    const path = artifacts.find(message =>
      message.target.name === name && message.target.kind.includes(kind))?.executable;
    if (!path) throw new Error(`Cargo did not report the ${name} binary (target kind ${kind})`);
    return path;
  }
  const host = artifacts.find(message =>
    message.target.name === 'windshare_host' && message.target.kind.includes('lib'));
  const output = messages.find(message =>
    message.reason === 'build-script-executed' && message.package_id === host?.package_id)?.out_dir;
  if (!output) throw new Error('Cargo did not report the native host build output');
  const shell = artifacts.find(message => message.target.name === 'windshare_shell' &&
    message.target.kind.includes('cdylib'))?.filenames?.find(path =>
    path.endsWith('.dll') || path.endsWith('.so'));
  return { executableFor, hostDirectory: output, ...(shell ? { shell } : {}) };
}

export function desktopArtifacts(messages) {
  const { executableFor, ...artifacts } = nativeArtifacts(messages);
  return { executable: executableFor('bin', 'windshare'), ...artifacts };
}

export function windowsInstallerArtifacts(messages) {
  const { executableFor, hostDirectory, shell } = nativeArtifacts(messages);
  // Read the installer's Go host directly so packaging never replaces the developer's DLL.
  return {
    executable: executableFor('bin', WINDOWS_BOOTSTRAP),
    probe: executableFor('bin', WINDOWS_PROBE),
    assetRenderer: executableFor('example', PACKAGE_ASSETS),
    library: join(hostDirectory, HOST_LIBRARY.win32), shell,
  };
}

function cargoMessages(command, env) {
  if (!command.length) throw new Error('Expected a Cargo build command');
  const build = spawnSync(command[0], [...command.slice(1), '--message-format=json-render-diagnostics'], {
    env, stdio: ['inherit', 'pipe', 'inherit'], encoding: 'utf8', maxBuffer: MAX_CARGO_OUTPUT_BYTES,
  });
  if (build.error) throw build.error;
  const messages = build.stdout.split(/\r?\n/u).filter(Boolean).map(line => JSON.parse(line));
  for (const message of messages) {
    if (message.reason === 'compiler-message' && message.message.rendered) {
      process.stderr.write(message.message.rendered);
    }
  }
  if (build.status !== 0) throw new Error(`Cargo build failed: ${build.status ?? build.signal}`);
  return messages;
}

export function buildWindowsPayload(cargo, options, env) {
  const args = [...options, '--features', 'windshare-desktop/windows-installer'];
  // A workspace build would relink the development executable with the
  // installer's taskbar identity whenever both builds use the same profile.
  const artifacts = windowsInstallerArtifacts(cargoMessages([
    ...cargo, 'build', '-p', 'windshare-desktop', '-p', 'windshare-shell',
    // A separate cargo run would rebuild shared dependencies with different features.
    '--lib', '--bin', WINDOWS_BOOTSTRAP, '--bin', WINDOWS_PROBE, '--example', PACKAGE_ASSETS, ...args,
  ], env));
  const runtime = cargoMessages([
    ...cargo, 'rustc', '-p', 'windshare-desktop', '--lib', '--crate-type', 'cdylib', ...args,
  ], env).find(message =>
    message.reason === 'compiler-artifact' && !message.profile.test &&
    message.target.name === 'windshare_desktop' && message.target.kind.includes('cdylib'))
    ?.filenames?.find(path => path.endsWith('.dll'));
  if (!runtime) throw new Error('Cargo did not report the Windows desktop runtime');
  return { ...artifacts, runtime };
}

export async function buildDesktop(command, env = process.env) {
  const hostLibrary = HOST_LIBRARY[process.platform];
  if (!hostLibrary) throw new Error('Unsupported desktop platform');
  const { executable, hostDirectory, shell } = desktopArtifacts(cargoMessages(command, env));
  // Cargo's intermediate layout is private; its messages bind the library from
  // this build to the executable, including fresh builds and custom target dirs.
  const library = join(dirname(executable), hostLibrary);
  await copyFile(join(hostDirectory, hostLibrary), library);
  console.log(JSON.stringify({ event: 'desktop.host_staged', executable, library, hostDirectory }));
  return { executable, library, ...(shell ? { shell } : {}) };
}

if (import.meta.main) {
  const args = process.argv.slice(2);
  const separator = args.indexOf('--');
  const command = separator < 0 ? args : args.slice(0, separator);
  const { executable } = await buildDesktop(command);
  if (separator >= 0) {
    const run = spawnSync(executable, args.slice(separator + 1), { stdio: 'inherit' });
    if (run.error) throw run.error;
    process.exitCode = run.status ?? 1;
  }
}
