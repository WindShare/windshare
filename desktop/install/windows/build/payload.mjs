import { spawnSync } from 'node:child_process';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { signingCommand } from './signing.mjs';

export const payloadBinaries = [
  'windshare.exe', 'windshare-probe.exe', 'windshare_desktop.dll',
  'windshare_host.dll', 'windshare_shell.dll',
];

const prepareScript = fileURLToPath(new URL('../prepare-payload.ps1', import.meta.url));

export function prepareWindowsPayload({ plan, sdk }, staging, run = spawnSync) {
  const { signing, channel, version, payloadKind } = plan;
  const prepare = run('powershell.exe', [
    '-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', prepareScript,
    '-Directory', staging, '-SdkBin', sdk.directory,
    ...(signing ? ['-SigningThumbprint', signing.thumbprint] : []),
  ], { stdio: 'inherit' });
  if (prepare.error || prepare.status !== 0) {
    throw prepare.error ?? new Error('Windows payload preparation failed');
  }

  // The manifest merge mutates the launcher. Sign the final staged bytes
  // before the host check and before Inno hashes them for recovery.
  if (signing) {
    const [tool, ...args] = signingCommand(sdk, signing);
    const files = payloadKind === 'msix' ? [...payloadBinaries, 'identity.msix'] : payloadBinaries;
    const sign = run(tool, [...args, ...files.map(name => join(staging, name))], { stdio: 'inherit' });
    // Timestamp failures can be warnings (exit 2). Only clean success is publishable.
    if (sign.error || sign.status !== 0) {
      throw sign.error ?? new Error('Windows payload signing failed (exit ' + sign.status + ')');
    }
  }
  console.log(JSON.stringify({
    event: 'windows_payload_prepared', channel, version, mode: payloadKind,
    signed: Boolean(signing), timestamped: Boolean(signing?.timestampUrl),
  }));
}
