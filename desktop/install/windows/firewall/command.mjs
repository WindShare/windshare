import { readFileSync } from 'node:fs';
import { gzipSync } from 'node:zlib';

const platform = new URL('../../../../internal/platformsetup/windows/', import.meta.url);

export const firewallExit = {
  unchanged: 10001, partial: 10002, unknown: 10003, absent: 10004, preserved: 10005,
  timeout: 1460, // Windows ERROR_TIMEOUT
};

// Setup receives one integer. Keep policy evidence independent of the low-word
// operation status, including when a different protocol was successfully added.
export const preservedBlockFlag = 1 << 16;

function encodeCommand(script) {
  const encoded = Buffer.from(script, 'utf16le').toString('base64');
  if (encoded.length > 32_000) throw new Error(`Firewall command exceeds Windows command line budget (${encoded.length})`);
  return encoded;
}

// Keep both scripts inside Setup. The elevated process must never load a
// script from a user-writable installation or temporary directory.
export function firewallCommands({
  inbound = readFileSync(new URL('inbound.ps1', platform), 'utf8'),
  rules = readFileSync(new URL('rules.ps1', platform), 'utf8'),
  elevate = readFileSync(new URL('elevate.ps1', platform), 'utf8'),
  queryTimeoutMilliseconds = 5000,
} = {}) {
  const probe = readFileSync(new URL('./probe.ps1', import.meta.url), 'utf8');
  const inspect = encodeCommand(`function Read-WindShareRules {
param($Executable)
$RuleAction = 'inspect'
${rules}
}
$absentExit = ${firewallExit.absent}
$timeoutExit = ${firewallExit.timeout}
$queryTimeoutMilliseconds = ${queryTimeoutMilliseconds}
${probe}`);
  const adapter = readFileSync(new URL('./configure.ps1', import.meta.url), 'utf8');
  // The outer command carries both programs. Pack the writer at build time
  // to stay within the Windows command line limit without staging a script.
  const encode = action => {
    const writer = action === 'add-missing' ? inbound + '\n' + rules : rules;
    return encodeCommand(`$RuleAction = '${action}'
$packedWriter = '${gzipSync(writer).toString('base64')}'
$unchangedExit = ${firewallExit.unchanged}
$partialExit = ${firewallExit.partial}
$preservedExit = ${firewallExit.preserved}
$preservedBlockFlag = ${preservedBlockFlag}
$unknownExit = ${firewallExit.unknown}
function Invoke-WindShareElevation {
${elevate}
}
${adapter}`);
  };
  return { inspect, add: encode('add-missing'), remove: encode('remove') };
}
