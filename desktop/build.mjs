import './node-runtime.mjs';
import { spawnSync } from 'node:child_process';
import { copyFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';

const MAX_CARGO_OUTPUT_BYTES = 64 * 1024 * 1024;
const WINDOWS_BOOTSTRAP = 'windshare-bootstrap';
const WINDOWS_PROBE = 'windshare-probe';
const WINDOWS_RUNTIME = 'windshare_runtime';
const PACKAGE_ASSETS = 'package_assets';
const HOST_LIBRARY = {
  win32: 'windshare_host.dll', darwin: 'libwindshare_host.dylib', linux: 'libwindshare_host.so',
};

function buildTargets(messages) {
  const artifacts = messages.filter(message =>
    message.reason === 'compiler-artifact' && !message.profile.test);
  function targetFor(kind, name) {
    return artifacts.find(message => message.target.name === name && message.target.kind.includes(kind));
  }
  function executableFor(kind, name) {
    const path = targetFor(kind, name)?.executable;
    if (!path) throw new Error(`Cargo did not report the ${name} binary (target kind ${kind})`);
    return path;
  }
  return { targetFor, executableFor };
}

function nativeArtifacts(messages) {
  const { targetFor, executableFor } = buildTargets(messages);
  const host = targetFor('lib', 'windshare_host');
  const output = messages.find(message =>
    message.reason === 'build-script-executed' && message.package_id === host?.package_id)?.out_dir;
  if (!output) throw new Error('Cargo did not report the native host build output');
  const shell = targetFor('cdylib', 'windshare_shell')?.filenames?.find(path =>
    path.endsWith('.dll') || path.endsWith('.so'));
  return { targetFor, executableFor, hostDirectory: output, shell };
}

export function desktopArtifacts(messages) {
  const { executableFor, hostDirectory, shell } = nativeArtifacts(messages);
  return { executable: executableFor('bin', 'windshare'), hostDirectory, ...(shell ? { shell } : {}) };
}

export function windowsInstallerArtifacts(messages) {
  const { targetFor, executableFor, hostDirectory, shell } = nativeArtifacts(messages);
  const runtime = targetFor('example', WINDOWS_RUNTIME)?.filenames?.find(path => path.endsWith('.dll'));
  if (!runtime) throw new Error('Cargo did not report the Windows desktop runtime');
  // Read the installer's Go host directly so packaging never replaces the developer's DLL.
  return {
    executable: executableFor('bin', WINDOWS_BOOTSTRAP),
    probe: executableFor('bin', WINDOWS_PROBE),
    assetRenderer: executableFor('example', PACKAGE_ASSETS),
    library: join(hostDirectory, HOST_LIBRARY.win32), shell, runtime,
  };
}

// Cargo may report other binaries and the test harness itself. Only the application
// from the tested package can be the CARGO_BIN_EXE_windshare used by this test.
export function testedDesktopExecutable(messages, testName, feature) {
  const test = messages.find(message => message.reason === 'compiler-artifact' &&
    message.target.kind.includes('test') && message.target.name === testName && message.profile.test);
  if (!test) throw new Error(`Cargo did not report the ${testName} integration test`);
  const { targetFor } = buildTargets(messages.filter(message => message.package_id === test.package_id));
  const app = targetFor('bin', 'windshare');
  if (!app?.executable || !app.features?.includes(feature)) {
    throw new Error(`Cargo did not report a windshare binary with feature ${feature} for ${testName}`);
  }
  return app.executable;
}

export function cargoMessages(command, env = process.env) {
  if (!command.length) throw new Error('Expected a Cargo build command');
  const build = spawnSync(command[0], [...command.slice(1), '--message-format=json-render-diagnostics'], {
    env, stdio: ['inherit', 'pipe', 'inherit'], encoding: 'utf8', maxBuffer: MAX_CARGO_OUTPUT_BYTES,
  });
  if (build.error) throw build.error;
  const messages = [];
  const lines = build.stdout.split(/\r?\n/u);
  for (const [index, line] of lines.entries()) {
    if (!line) continue;
    const message = JSON.parse(line);
    messages.push(message);
    // After build-finished, cargo test forwards ordinary test output, including failures.
    if (message.reason === 'build-finished') {
      process.stdout.write(lines.slice(index + 1).join('\n'));
      break;
    }
    if (message.reason === 'compiler-message' && message.message.rendered) {
      process.stderr.write(message.message.rendered);
    }
  }
  if (build.status !== 0) throw new Error(`Cargo command failed: ${build.status ?? build.signal}`);
  return messages;
}

export function buildWindowsPayload(cargo, options, env) {
  const args = [...options, '--features', 'windshare-desktop/windows-installer'];
  // A workspace build would relink the development executable with the
  // installer's taskbar identity whenever both builds use the same profile.
  return windowsInstallerArtifacts(cargoMessages([
    ...cargo, 'build', '-p', 'windshare-desktop', '-p', 'windshare-shell',
    // A separate cargo run would rebuild shared dependencies with different features.
    '--lib', '--bin', WINDOWS_BOOTSTRAP, '--bin', WINDOWS_PROBE,
    '--example', WINDOWS_RUNTIME, '--example', PACKAGE_ASSETS, ...args,
  ], env));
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
