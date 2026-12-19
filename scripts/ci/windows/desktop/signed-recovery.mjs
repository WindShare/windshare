import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import { findInnoCompiler } from '../../../../desktop/install/windows/build-installer.mjs';
import { resolveWindowsSdk } from '../../../../desktop/install/windows/build/sdk.mjs';
import { innoSignTool } from '../../../../desktop/install/windows/build/signing.mjs';
import { resolveWindowsPackagingPlan } from '../../../../desktop/install/windows/plan.mjs';
import { fixture, preflightRejected, quiet } from './installer-fixture.mjs';

// Reuse the isolated CI certificate. Never select a developer's default signing key.
test('signed uninstall messages survive an interrupted registration and protect edited files', t => {
  const signingThumbprint = process.argv[2];
  assert.ok(signingThumbprint);
  const plan = resolveWindowsPackagingPlan({ signingThumbprint });
  const signTool = innoSignTool(resolveWindowsSdk(plan), plan.signing);
  const { root, app, build, install, uninstall, selector } = fixture(t);
  const setup = build('1.0.0.0', 'signed', { signTool });

  // Stop after Inno closes the .msg file and before it publishes the uninstall key.
  const script = join(root, 'test.iss');
  const abruptExit = 89;
  const source = readFileSync(script, 'utf8')
    .replace(/^OutputBaseFilename=.*$/mu, 'OutputBaseFilename=interrupted')
    .replace('CreateUninstallRegKey=PrepareUninstallRegistration', 'CreateUninstallRegKey=InterruptRegistration');
  writeFileSync(script, source + `
procedure ExitFixture(Code: LongWord); external 'ExitProcess@kernel32.dll stdcall';
function InterruptRegistration: Boolean;
begin
  Result := PrepareUninstallRegistration;
  if ExtractionStage = esFiles then ExitFixture(${abruptExit});
end;
`);
  execFileSync(findInnoCompiler(), ['/Q', signTool.option, script], quiet);
  install(join(root, 'interrupted.exe'), abruptExit);
  const msg = join(app, 'unins000.msg');
  const original = readFileSync(msg);
  assert.ok(original.length);
  writeFileSync(msg, 'personal');
  assert.match(install(setup, preflightRejected), /reason=unexpected_file\b/u);
  assert.equal(readFileSync(msg, 'utf8'), 'personal');
  writeFileSync(msg, original);
  assert.match(install(setup), /event=desktop_attempt_recovered\b/u);
  assert.ok(existsSync(selector));
  assert.ok(!existsSync(join(app, 'unins001.exe')));
  execFileSync('pwsh.exe', ['-NoProfile', '-NonInteractive', '-Command', `
    $signature = Get-AuthenticodeSignature -LiteralPath $env:TEST_UNINSTALLER
    if ($signature.SignerCertificate.Thumbprint -ne $env:TEST_SIGNER -or $signature.Status -eq 'HashMismatch') {
      throw "Invalid uninstaller signature: $($signature.Status)"
    }
  `], {
    ...quiet, env: { ...process.env, TEST_UNINSTALLER: uninstall, TEST_SIGNER: signingThumbprint },
  });
});
