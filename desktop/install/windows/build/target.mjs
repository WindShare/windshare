import { open } from 'node:fs/promises';
import { basename } from 'node:path';

const DOS_HEADER_SIZE = 64;
const PE_OFFSET = 0x3c;
const PE_MACHINE = 4;
const MACHINE_X64 = 0x8664;
const MACHINE_ARM64 = 0xaa64;

// Cargo target overrides and emulated Node hosts can disagree with process.arch.
// Read just the DOS header and the PE signature and Machine word of each artifact.
async function windowsMachine(path) {
  const file = await open(path, 'r');
  try {
    const dos = Buffer.alloc(DOS_HEADER_SIZE);
    const pe = Buffer.alloc(PE_MACHINE + 2);
    if ((await file.read(dos)).bytesRead !== dos.length || dos.toString('latin1', 0, 2) !== 'MZ' ||
        (await file.read(pe, 0, pe.length, dos.readUInt32LE(PE_OFFSET))).bytesRead !== pe.length ||
        pe.toString('latin1', 0, PE_MACHINE) !== 'PE\0\0') {
      throw new Error('Invalid Windows PE header in ' + basename(path));
    }
    const machine = pe.readUInt16LE(PE_MACHINE);
    if (machine === MACHINE_X64) return 'x64';
    if (machine === MACHINE_ARM64) return 'arm64';
    throw new Error('Unsupported Windows PE machine 0x' + machine.toString(16) + ' in ' + basename(path));
  } finally {
    await file.close();
  }
}

export async function windowsPayloadArchitecture({ executable, probe, runtime, library, shell }) {
  if (!shell) throw new Error('Cargo did not report the Explorer DLL');
  if (!probe) throw new Error('Cargo did not report the Windows installer probe');
  if (!runtime) throw new Error('Cargo did not report the Windows desktop runtime');
  const files = [executable, probe, runtime, library, shell];
  const architectures = await Promise.all(files.map(windowsMachine));
  if (new Set(architectures).size !== 1) {
    throw new Error('Windows payload architecture mismatch: ' +
      files.map((path, i) => basename(path) + '=' + architectures[i]).join(', '));
  }
  return architectures[0];
}
