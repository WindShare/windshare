import { readFileSync } from 'node:fs';

const platform = new URL('../../../../internal/platformsetup/windows/', import.meta.url);

// Outside the writer's own error and cancellation codes.
export const firewallExit = { unchanged: 10001, partial: 10002 };

// Keep both scripts inside Setup. The elevated process must never load a
// script from a user-writable installation or temporary directory.
export function firewallCommands({
  rules = readFileSync(new URL('rules.ps1', platform), 'utf8'),
  elevate = readFileSync(new URL('elevate.ps1', platform), 'utf8'),
} = {}) {
  const adapter = readFileSync(new URL('./configure.ps1', import.meta.url), 'utf8');
  const script = `function Write-WindShareRules {
${rules}
}
function Invoke-WindShareElevation {
${elevate}
}
${adapter}`;
  // Bind the operation at build time. Neither Setup arguments nor saved
  // installation preferences may turn a repair into a reset or removal.
  const encode = action => {
    const command = "$RuleAction = '" + action + "'\n" +
      '$unchangedExit = ' + firewallExit.unchanged + '\n$partialExit = ' + firewallExit.partial + '\n' + script;
    const encoded = Buffer.from(command, 'utf16le').toString('base64');
    if (encoded.length > 32_000) throw new Error('Firewall command exceeds Windows command line budget');
    return encoded;
  };
  return { add: encode('add-missing'), remove: encode('remove') };
}
