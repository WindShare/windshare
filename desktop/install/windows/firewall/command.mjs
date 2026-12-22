import { readFileSync } from 'node:fs';

const platform = new URL('../../../../internal/platformsetup/windows/', import.meta.url);

// Keep both scripts inside Setup. The elevated process must never load a
// script from a user-writable installation or temporary directory.
export function firewallCommand({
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
  return Buffer.from(script, 'utf16le').toString('base64');
}
