import assert from 'node:assert/strict';
import test from 'node:test';
import { innoSignTool } from './build/signing.mjs';
import { renderInnoScript } from './inno.mjs';
import { resolveWindowsPackagingPlan } from './plan.mjs';

function render({ architecture = 'x64', ...options }) {
  const plan = resolveWindowsPackagingPlan(options);
  const { config } = plan.forTarget(architecture);
  return renderInnoScript({
    config,
    signTool: innoSignTool({ directory: 'SDK' }, plan.signing)?.name,
    readPayload: () => Buffer.from('Assets\\logo-44.png\r\n'),
    displayVersion: plan.displayVersion,
    stagingDir: 'C:\\stage',
    outputDir: 'C:\\out',
    outputBaseName: 'windshare-desktop',
  });
}

const signed = {
  signingThumbprint: 'ab'.repeat(20), publisher: 'CN=WindShare', timestampUrl: 'https://tsa.example.com/',
};
const release = { channel: 'release', releaseVersion: 'v0.3.2' };

test('each channel has an independent per-user installer and no bundled CLI', () => {
  const classic = render({ ...release, registrationMode: 'classic' });
  const development = render({});
  assert.match(classic, /^DefaultDirName=\{localappdata\}\\Programs\\WindShare Desktop$/mu);
  assert.match(development, /^DefaultDirName=\{localappdata\}\\Programs\\WindShare Desktop Dev$/mu);
  assert.match(classic, /^ArchitecturesAllowed=x64compatible$/mu);
  assert.match(render({ architecture: 'arm64' }), /^ArchitecturesAllowed=arm64$/mu);

  for (const script of [classic, development, render({ registrationMode: 'sparse-msix' })]) {
    assert.match(script, /^PrivilegesRequired=lowest$/mu);
    assert.match(script, /^CloseApplications=no$/mu);
    assert.match(script, /^RestartApplications=no$/mu);
    assert.doesNotMatch(script, /wind\.exe|ChangesEnvironment=yes/iu);
    assert.doesNotMatch(script, /supershare|filesandordirs/iu);
    assert.doesNotMatch(script, /Source:.*windshare-app\.ico/u);
    assert.match(script, /THIRD_PARTY_LICENSES/u);
  }
});

test('only signed installers use a compiler-defined SignTool without embedding its arguments', () => {
  const classic = { ...release, registrationMode: 'classic' };
  assert.doesNotMatch(render(classic), /^(SignTool|SignedUninstaller)=/mu);
  for (const options of [
    { ...classic, signingThumbprint: signed.signingThumbprint, timestampUrl: signed.timestampUrl },
    { ...release, registrationMode: 'sparse-msix', ...signed },
  ]) {
    const script = render(options);
    assert.match(script, /^SignTool=windshare$/mu);
    assert.ok(!script.includes(signed.signingThumbprint));
    assert.ok(!script.includes(signed.timestampUrl));
  }
});

test('classic and sparse package builds carry only the files needed by their registration mode', () => {
  const classic = render({ ...release, registrationMode: 'classic' });
  assert.doesNotMatch(classic, /identity\.msix|AppxManifest\.xml"|register-identity\.ps1|resources\.pri/u);

  const sparse = { registrationMode: 'sparse-msix' };
  const loose = render(sparse);
  assert.match(loose, /Source:.*AppxManifest\.xml/u);
  assert.doesNotMatch(loose, /identity\.msix/u);
  for (const script of [render({ ...sparse, ...signed }), render({ ...release, ...sparse, ...signed })]) {
    assert.match(script, /Source:.*identity\.msix/u);
    assert.doesNotMatch(script, /Source:.*AppxManifest\.xml/u);
  }
  for (const script of [loose, render({ ...release, ...sparse, ...signed })]) {
    assert.doesNotMatch(script, /^\[Registry\]$/mu);
    assert.match(script, /Source:.*resources\.pri/u);
    assert.match(script, /Source:.*identity\.json/u);
    assert.match(script, /Source:.*register-identity\.ps1/u);
    assert.match(script, /Source:.*Assets\\\*\.png/u);
  }
});
