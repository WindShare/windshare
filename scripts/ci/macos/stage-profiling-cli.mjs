import { copyFile } from 'node:fs/promises';
import { cargoMessages, testedDesktopExecutable } from '../../../desktop/build.mjs';

const feature = 'motion-profile';
const testName = 'motion_profile_tests';
const destination = process.argv[2];
if (!destination) throw new Error('Expected a destination for the profiling CLI');

const messages = cargoMessages([
  'rustup', 'run', 'stable', 'cargo', 'test', '--locked', '--manifest-path', 'desktop/Cargo.toml',
  '-p', 'windshare-desktop', '--features', feature, '--test', testName,
]);
const executable = testedDesktopExecutable(messages, testName, feature);
// A later Cargo invocation can replace the executable in the shared target directory.
await copyFile(executable, destination);
console.log(JSON.stringify({ event: 'macos_profiling_cli_staged', testName, feature, executable, destination }));
