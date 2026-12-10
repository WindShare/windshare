import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { cp, mkdir, mkdtemp, readdir, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  BUNDLE_HOST_FILES,
  BUNDLE_HOST_LOCKFILE,
  BUNDLE_RUNTIME_SCRIPTS,
  HOST_DIR_RELATIVE,
  SCRIPT_DIR_RELATIVE,
  sha256File,
  WEB_DIST_RELATIVE,
} from './bundle.mjs';
import { packageCloudflareBundle } from './package.mjs';
import {
  attestationCommandEnv,
  DEFAULT_RELEASE_REPO,
  DEFAULT_RELEASE_SOURCE_REF,
  downloadReleaseAsset,
  fetchAndExtractReleaseBundle,
  parseBundleChecksum,
  parseReleaseAttestationBundle,
  RELEASE_SIGNER_WORKFLOW_PATH,
  releaseAttestationAssetName,
  resolveReleaseAssets,
  validateReleaseRepo,
  verifyReleaseAttestation,
} from './fetch.mjs';

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../../../..');
const releaseFetchScript = join(repositoryRoot, 'scripts/deploy/cloudflare/release/fetch.mjs');
const runScript = join(repositoryRoot, 'scripts/deploy/cloudflare/run.mjs');
const validCommit = 'abcdef0123456789abcdef0123456789abcdef01';
const baseEnv = {
  CLOUDFLARE_API_TOKEN: 'cf-token-value',
  CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
  CLOUDFLARE_WORKER_NAME: 'my-relay',
  WINDSHARE_OWNER_PASSWORD: 'owner-password-minimum-16',
};

function releasePayload(version, assets) {
  return {
    tag_name: version,
    draft: false,
    prerelease: false,
    html_url: `https://github.com/WindShare/windshare/releases/tag/${version}`,
    assets,
  };
}

function standardAssets(version) {
  const archive = `windshare-cloudflare-${version}.tar.gz`;
  const attestation = releaseAttestationAssetName(version);
  return [
    {
      name: 'SHA256SUMS',
      url: 'https://api.github.com/repos/WindShare/windshare/releases/assets/10',
      browser_download_url: `https://github.com/WindShare/windshare/releases/download/${version}/SHA256SUMS`,
    },
    {
      name: archive,
      url: 'https://api.github.com/repos/WindShare/windshare/releases/assets/11',
      browser_download_url: `https://github.com/WindShare/windshare/releases/download/${version}/${archive}`,
    },
    {
      name: attestation,
      url: 'https://api.github.com/repos/WindShare/windshare/releases/assets/12',
      browser_download_url: `https://github.com/WindShare/windshare/releases/download/${version}/${attestation}`,
    },
  ];
}

test('validateReleaseRepo checks owner/repo format and defaults to official repo', () => {
  assert.equal(validateReleaseRepo(''), DEFAULT_RELEASE_REPO);
  assert.equal(validateReleaseRepo('custom-org/windshare-fork'), 'custom-org/windshare-fork');
  assert.throws(() => validateReleaseRepo('not-a-repo'), /CLOUDFLARE_RELEASE_REPO/);
});

test('CLI preflight converges on run.mjs --validate while release/fetch.mjs stays strictly fetch-only', async () => {
  const workDir = await mkdtemp(join(tmpdir(), 'windshare-cf-preflight-test-'));
  try {
    const unpinnedOutputPath = join(workDir, 'unpinned-github-output');
    const validUnpinned = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: {
        ...process.env,
        ...baseEnv,
        GITHUB_ACTIONS: 'true',
        GITHUB_OUTPUT: unpinnedOutputPath,
        CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true',
        INPUT_VERSION: '   ',
      },
    });
    assert.equal(validUnpinned.status, 0, validUnpinned.stderr);
    const unpinnedLines = validUnpinned.stdout.trim().split(/\r?\n/);
    assert.ok(unpinnedLines.some(line => line === `::add-mask::${baseEnv.WINDSHARE_OWNER_PASSWORD}`));
    assert.ok(unpinnedLines.some(line => line === `::add-mask::${baseEnv.CLOUDFLARE_WORKER_NAME}`));
    const unpinnedLog = JSON.parse(unpinnedLines.at(-1));
    assert.equal(unpinnedLog.event, 'deployment_inputs_validated');
    assert.equal(unpinnedLog.mode, 'full');
    assert.equal(Object.hasOwn(unpinnedLog, 'source'), false);
    assert.equal(Object.hasOwn(unpinnedLog, 'build'), false);
    assert.equal(Object.hasOwn(unpinnedLog, 'version'), false);
    assert.equal(await readFile(unpinnedOutputPath, 'utf8'), 'mode=full\n');

    const pinnedOutputPath = join(workDir, 'pinned-github-output');
    const validPinned = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: {
        ...process.env,
        ...baseEnv,
        GITHUB_OUTPUT: pinnedOutputPath,
        CLOUDFLARE_DEPLOYMENT_MODE: 'relay-only',
        CLOUDFLARE_AUTO_DEPLOY_MAIN: 'true',
        INPUT_VERSION: ' v0.1.10 ',
      },
    });
    assert.equal(validPinned.status, 0, validPinned.stderr);
    const pinnedLog = JSON.parse(validPinned.stdout.trim());
    assert.equal(pinnedLog.event, 'deployment_inputs_validated');
    assert.equal(pinnedLog.mode, 'relay-only');
    assert.equal(pinnedLog.version, 'v0.1.10');
    assert.equal(Object.hasOwn(pinnedLog, 'source'), false);
    assert.equal(Object.hasOwn(pinnedLog, 'build'), false);
    assert.equal(await readFile(pinnedOutputPath, 'utf8'), 'mode=relay-only\n');

    const invalidVersion = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv, INPUT_VERSION: 'v01.0.0' },
    });
    assert.equal(invalidVersion.status, 1);
    assert.equal(JSON.parse(invalidVersion.stderr).event, 'deployment_inputs_invalid');
    assert.match(invalidVersion.stderr, /Invalid release version/);

    const missingToken = spawnSync(process.execPath, [runScript, '--validate'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv, CLOUDFLARE_API_TOKEN: '', INPUT_VERSION: '' },
    });
    assert.equal(missingToken.status, 1);
    assert.equal(JSON.parse(missingToken.stderr).event, 'deployment_inputs_invalid');
    assert.match(missingToken.stderr, /CLOUDFLARE_API_TOKEN/);

    // Real deploy execution ignores INPUT_VERSION (validates credentials/inputs without reading workflow_dispatch version).
    const deployIgnoresInputVersion = spawnSync(process.execPath, [runScript], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv, CLOUDFLARE_API_TOKEN: '', INPUT_VERSION: 'v01.0.0' },
    });
    assert.equal(deployIgnoresInputVersion.status, 1);
    const deployError = JSON.parse(deployIgnoresInputVersion.stderr);
    assert.equal(deployError.event, 'deployment_failed');
    assert.match(deployError.message, /CLOUDFLARE_API_TOKEN/);

    const removedSourceFlag = spawnSync(process.execPath, [runScript, '--validate', '--source', 'release'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv },
    });
    assert.equal(removedSourceFlag.status, 1);
    assert.equal(JSON.parse(removedSourceFlag.stderr).event, 'deployment_inputs_invalid');

    const sourceWithoutValidate = spawnSync(process.execPath, [runScript, '--source', 'main'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv },
    });
    assert.equal(sourceWithoutValidate.status, 1);
    assert.equal(JSON.parse(sourceWithoutValidate.stderr).event, 'deployment_failed');

    for (const retiredFlag of ['--validate-main', '--validate-only']) {
      const retired = spawnSync(process.execPath, [runScript, retiredFlag], {
        encoding: 'utf8',
        windowsHide: true,
        env: { ...process.env, ...baseEnv },
      });
      assert.equal(retired.status, 1);
    }

    const retiredFetchFlag = spawnSync(process.execPath, [
      releaseFetchScript,
      'fetch',
      '--validate-inputs',
      '--out',
      join(workDir, 'unused'),
    ], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv },
    });
    assert.equal(retiredFetchFlag.status, 1);

    const unexpectedSubcommand = spawnSync(process.execPath, [releaseFetchScript, 'validate-main'], {
      encoding: 'utf8',
      windowsHide: true,
      env: { ...process.env, ...baseEnv },
    });
    assert.equal(unexpectedSubcommand.status, 1);
    assert.match(unexpectedSubcommand.stderr, /Usage: fetch\.mjs fetch \[--repo <owner\/repo>\] \[--version <vX\.Y\.Z>\] \[--out <dir>\]/);
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});

test('resolveReleaseAssets requires the Cloudflare bundle, SHA256SUMS, and release attestation asset and rejects drafts or prereleases', async () => {
  const fetchMissingBundle = async () => new Response(JSON.stringify(releasePayload('v0.1.9', [
    { name: 'SHA256SUMS', url: 'https://api.github.com/repos/WindShare/windshare/releases/assets/1', browser_download_url: 'https://github.com/WindShare/windshare/releases/download/v0.1.9/SHA256SUMS' },
  ])), { status: 200 });
  await assert.rejects(
    () => resolveReleaseAssets({ releaseRepo: DEFAULT_RELEASE_REPO, fetchImpl: fetchMissingBundle }),
    /does not include required asset\(s\): windshare-cloudflare-v0\.1\.9\.tar\.gz, windshare-release-v0\.1\.9\.attestation\.json.*Deploy private relay \(main source\)/,
  );

  const fetchMissingAttestation = async () => new Response(
    JSON.stringify(releasePayload('v0.1.10', standardAssets('v0.1.10').slice(0, 2))),
    { status: 200 },
  );
  await assert.rejects(
    () => resolveReleaseAssets({ releaseRepo: DEFAULT_RELEASE_REPO, fetchImpl: fetchMissingAttestation }),
    /windshare-release-v0\.1\.10\.attestation\.json.*Deploy private relay \(main source\)/,
  );

  const fetchPrerelease = async () => new Response(JSON.stringify({
    ...releasePayload('v0.2.0', standardAssets('v0.2.0')),
    prerelease: true,
  }), { status: 200 });
  await assert.rejects(
    () => resolveReleaseAssets({ releaseRepo: DEFAULT_RELEASE_REPO, fetchImpl: fetchPrerelease }),
    /prerelease.*Deploy private relay \(main source\)/,
  );

  const fetchNotFound = async () => new Response('not found', { status: 404 });
  await assert.rejects(
    () => resolveReleaseAssets({ releaseRepo: DEFAULT_RELEASE_REPO, fetchImpl: fetchNotFound }),
    /No published release was found.*Deploy private relay \(main source\)/,
  );
  await assert.rejects(
    () => resolveReleaseAssets({ releaseRepo: DEFAULT_RELEASE_REPO, requestedVersion: 'v0.9.9', fetchImpl: fetchNotFound }),
    /v0\.9\.9 was not found/,
  );
});

test('downloadReleaseAsset drops Authorization on redirects and rejects untrusted redirect hosts', async () => {
  const seen = [];
  const fetchRedirect = async (url, init) => {
    seen.push({ url, auth: init.headers.Authorization ?? null });
    if (url.startsWith('https://api.github.com/')) {
      return new Response(null, {
        status: 302,
        headers: { location: 'https://release-assets.githubusercontent.com/github-production-release-asset/bundle.tar.gz?sig=1' },
      });
    }
    return new Response(Uint8Array.from([1, 2, 3]), { status: 200 });
  };
  const bytes = await downloadReleaseAsset(standardAssets('v0.1.10')[1], {
    token: 'ghs_secret_token',
    maxBytes: 1024,
    fetchImpl: fetchRedirect,
  });
  assert.deepEqual([...bytes], [1, 2, 3]);
  assert.deepEqual(seen, [
    { url: 'https://api.github.com/repos/WindShare/windshare/releases/assets/11', auth: 'Bearer ghs_secret_token' },
    { url: 'https://release-assets.githubusercontent.com/github-production-release-asset/bundle.tar.gz?sig=1', auth: null },
  ]);

  const fetchEvilRedirect = async () => new Response(null, {
    status: 302,
    headers: { location: 'https://evil.example.com/bundle.tar.gz' },
  });
  await assert.rejects(
    () => downloadReleaseAsset(standardAssets('v0.1.10')[1], { token: 'ghs_secret', maxBytes: 1024, fetchImpl: fetchEvilRedirect }),
    /unexpected host/,
  );
});

test('releaseAttestationAssetName and parseReleaseAttestationBundle enforce canonical naming and JSON object shape', () => {
  assert.equal(releaseAttestationAssetName('v0.1.10'), 'windshare-release-v0.1.10.attestation.json');
  assert.throws(() => releaseAttestationAssetName('v01.0.0'), /Invalid release version/);

  const valid = JSON.stringify({ mediaType: 'application/vnd.dev.sigstore.bundle.v0.3+json', dsseEnvelope: {} }) + '\n';
  assert.equal(parseReleaseAttestationBundle(Buffer.from(valid, 'utf8'), 'windshare-release-v0.1.10.attestation.json'), valid);

  for (const invalid of ['', 'not-json', '[]', '"text"', 'null', '123']) {
    assert.throws(
      () => parseReleaseAttestationBundle(Buffer.from(invalid, 'utf8'), 'windshare-release-v0.1.10.attestation.json'),
      /Invalid Sigstore attestation bundle JSON/,
    );
  }
  assert.throws(
    () => parseReleaseAttestationBundle(Uint8Array.from([0xff, 0xfe]), 'windshare-release-v0.1.10.attestation.json'),
    /Invalid Sigstore attestation bundle JSON/,
  );
});

test('verifyReleaseAttestation scrubs secrets from child env and enforces repo, workflow, ref, and runner policy', () => {
  const scrubbed = attestationCommandEnv({
    PATH: '/usr/bin',
    HOME: '/home/runner',
    CLOUDFLARE_API_TOKEN: 'secret-token',
    WINDSHARE_OWNER_PASSWORD: 'secret-password',
    GH_TOKEN: 'ghs_token',
    GITHUB_TOKEN: 'ghs_token',
  });
  assert.deepEqual(scrubbed, { PATH: '/usr/bin', HOME: '/home/runner' });

  const calls = [];
  const fakeSpawn = (program, args, options) => {
    calls.push({ program, args, env: options.env });
    return { status: 0, stdout: 'Verified\n', stderr: '' };
  };

  const official = verifyReleaseAttestation({
    archivePath: '/tmp/bundle.tar.gz',
    bundlePath: '/tmp/windshare-release-v0.1.10.attestation.json',
    releaseRepo: DEFAULT_RELEASE_REPO,
    spawnImpl: fakeSpawn,
    env: { PATH: '/usr/bin', CLOUDFLARE_API_TOKEN: 'secret', GH_TOKEN: 'token' },
  });
  assert.equal(official.signerWorkflow, `${DEFAULT_RELEASE_REPO}/${RELEASE_SIGNER_WORKFLOW_PATH}`);
  assert.equal(calls[0].program, 'gh');
  assert.deepEqual(calls[0].args, [
    'attestation',
    'verify',
    '/tmp/bundle.tar.gz',
    '--bundle',
    '/tmp/windshare-release-v0.1.10.attestation.json',
    '--repo',
    DEFAULT_RELEASE_REPO,
    '--signer-workflow',
    `${DEFAULT_RELEASE_REPO}/${RELEASE_SIGNER_WORKFLOW_PATH}`,
    '--deny-self-hosted-runners',
    '--source-ref',
    DEFAULT_RELEASE_SOURCE_REF,
  ]);
  assert.deepEqual(calls[0].env, { PATH: '/usr/bin' });

  const customFork = verifyReleaseAttestation({
    archivePath: '/tmp/bundle.tar.gz',
    bundlePath: '/tmp/windshare-release-v0.1.10.attestation.json',
    releaseRepo: 'alice/windshare',
    spawnImpl: fakeSpawn,
    env: { PATH: '/usr/bin' },
  });
  assert.equal(customFork.signerWorkflow, `alice/windshare/${RELEASE_SIGNER_WORKFLOW_PATH}`);
  assert.equal(calls[1].args.includes('--source-ref'), false);

  assert.throws(
    () => verifyReleaseAttestation({
      archivePath: '/tmp/bundle.tar.gz',
      bundlePath: '/tmp/windshare-release-v0.1.10.attestation.json',
      releaseRepo: DEFAULT_RELEASE_REPO,
      spawnImpl: () => ({ status: 1, stdout: '', stderr: 'signature mismatch' }),
      env: { PATH: '/usr/bin' },
    }),
    /attestation verification failed.*signature mismatch/,
  );
});

test('fetchAndExtractReleaseBundle verifies SHA-256 and provenance attestation before extracting', async () => {
  const workDir = await mkdtemp(join(tmpdir(), 'windshare-cf-fetch-test-'));
  try {
    const repoDir = join(workDir, 'repo');
    const scriptDst = join(repoDir, SCRIPT_DIR_RELATIVE);
    const hostDst = join(repoDir, HOST_DIR_RELATIVE);
    const webDst = join(repoDir, WEB_DIST_RELATIVE);
    await mkdir(scriptDst, { recursive: true });
    await mkdir(join(hostDst, 'build'), { recursive: true });
    await mkdir(webDst, { recursive: true });
    for (const file of BUNDLE_RUNTIME_SCRIPTS) {
      const dst = join(scriptDst, file);
      await mkdir(dirname(dst), { recursive: true });
      await cp(join(repositoryRoot, SCRIPT_DIR_RELATIVE, file), dst);
    }
    for (const file of BUNDLE_HOST_FILES) {
      await cp(join(repositoryRoot, HOST_DIR_RELATIVE, file), join(hostDst, file));
    }
    await writeFile(join(hostDst, 'build/index.js'), 'export default class {}\n', 'utf8');
    await writeFile(join(hostDst, 'build/index_bg.wasm'), Buffer.from([0x00, 0x61, 0x73, 0x6d]), 'binary');
    await writeFile(join(hostDst, 'build/package.json'), '{"type":"module"}\n', 'utf8');
    await writeFile(join(webDst, 'index.html'), '<!doctype html>\n', 'utf8');
    const expectedLockSha = await sha256File(join(repoDir, BUNDLE_HOST_LOCKFILE));

    const packaged = await packageCloudflareBundle({
      repositoryRoot: repoDir,
      outDir: join(workDir, 'packaged'),
      version: 'v0.1.10',
      commitSha: validCommit,
    });
    const archiveBytes = await readFile(packaged.archivePath);
    const checksumsText = `${packaged.sha256}  ${packaged.archiveName}\n`;
    assert.equal(parseBundleChecksum(checksumsText, packaged.archiveName), packaged.sha256);

    const attestationName = releaseAttestationAssetName('v0.1.10');
    const sampleAttestation = JSON.stringify({ mediaType: 'application/vnd.dev.sigstore.bundle.v0.3+json', dsseEnvelope: {} }) + '\n';
    const makeFetch = ({ tamperArchive = false, omitAttestation = false, invalidAttestation = false, metadataCalls = [] } = {}) => async url => {
      if (url.includes('/attestations/')) {
        assert.fail(`unexpected GitHub Attestations API call: ${url}`);
      }
      if (url.endsWith('/releases/latest') || url.endsWith('/releases/tags/v0.1.10')) {
        metadataCalls.push(url);
        const assets = omitAttestation ? standardAssets('v0.1.10').slice(0, 2) : standardAssets('v0.1.10');
        return new Response(JSON.stringify(releasePayload('v0.1.10', assets)), { status: 200 });
      }
      if (url.endsWith('/SHA256SUMS') || url.endsWith('/assets/10')) {
        return new Response(checksumsText, { status: 200 });
      }
      if (url.endsWith(`/${packaged.archiveName}`) || url.endsWith('/assets/11')) {
        const payload = tamperArchive ? Buffer.concat([archiveBytes, Buffer.from('x')]) : archiveBytes;
        return new Response(payload, { status: 200 });
      }
      if (url.endsWith(`/${attestationName}`) || url.endsWith('/assets/12')) {
        return new Response(invalidAttestation ? 'not-a-bundle' : sampleAttestation, { status: 200 });
      }
      return new Response('unexpected url ' + url, { status: 404 });
    };

    const verifiedSpawn = (program, args) => {
      assert.equal(program, 'gh');
      assert.equal(args[0], 'attestation');
      assert.equal(args[1], 'verify');
      const bundleIndex = args.indexOf('--bundle');
      assert.ok(bundleIndex > 0);
      assert.ok(args[bundleIndex + 1].endsWith(attestationName));
      return { status: 0, stdout: 'Verified\n', stderr: '' };
    };

    // Omitting requestedVersion resolves /releases/latest in a single metadata request and verifies the Release attestation asset.
    const latestCalls = [];
    const latestOut = join(workDir, 'extracted-latest');
    const latestFetched = await fetchAndExtractReleaseBundle({
      releaseRepo: DEFAULT_RELEASE_REPO,
      requestedVersion: null,
      outDir: latestOut,
      fetchImpl: makeFetch({ metadataCalls: latestCalls }),
      spawnImpl: verifiedSpawn,
    });
    assert.equal(latestCalls.length, 1);
    assert.match(latestCalls[0], /\/releases\/latest$/);
    assert.equal(latestFetched.version, 'v0.1.10');
    assert.equal(latestFetched.revision, validCommit);
    assert.equal(latestFetched.sha256, packaged.sha256);
    assert.equal(latestFetched.lockSha256, expectedLockSha);
    assert.equal(latestFetched.attestationAsset, attestationName);
    assert.equal(latestFetched.signerWorkflow, `${DEFAULT_RELEASE_REPO}/${RELEASE_SIGNER_WORKFLOW_PATH}`);
    // Temporary archive and attestation bundle files must be cleaned up.
    assert.deepEqual(await readdir(latestOut), ['windshare-cloudflare-v0.1.10']);

    // Pinning requestedVersion resolves /releases/tags/<version> in a single metadata request.
    const pinnedCalls = [];
    const pinnedFetched = await fetchAndExtractReleaseBundle({
      releaseRepo: DEFAULT_RELEASE_REPO,
      requestedVersion: 'v0.1.10',
      outDir: join(workDir, 'extracted-pinned'),
      fetchImpl: makeFetch({ metadataCalls: pinnedCalls }),
      spawnImpl: verifiedSpawn,
    });
    assert.equal(pinnedCalls.length, 1);
    assert.match(pinnedCalls[0], /\/releases\/tags\/v0\.1\.10$/);
    assert.equal(pinnedFetched.version, 'v0.1.10');

    // Invalid version format fails before any HTTP request.
    await assert.rejects(
      () => fetchAndExtractReleaseBundle({
        releaseRepo: DEFAULT_RELEASE_REPO,
        requestedVersion: 'v01.0.0',
        outDir: join(workDir, 'invalid-version'),
        fetchImpl: () => assert.fail('should reject invalid version before fetching'),
      }),
      /Invalid release version/,
    );

    // SHA-256 mismatch aborts before attestation download or extraction.
    await assert.rejects(
      () => fetchAndExtractReleaseBundle({
        releaseRepo: DEFAULT_RELEASE_REPO,
        requestedVersion: 'v0.1.10',
        outDir: join(workDir, 'tampered'),
        fetchImpl: makeFetch({ tamperArchive: true }),
        spawnImpl: () => assert.fail('should reject SHA-256 mismatch before verifying attestation'),
      }),
      /SHA-256 mismatch/,
    );

    // Missing attestation asset aborts at release metadata resolution before downloading or creating outDir.
    const unattestedOut = join(workDir, 'unattested');
    await assert.rejects(
      () => fetchAndExtractReleaseBundle({
        releaseRepo: DEFAULT_RELEASE_REPO,
        requestedVersion: 'v0.1.10',
        outDir: unattestedOut,
        fetchImpl: makeFetch({ omitAttestation: true }),
        spawnImpl: () => assert.fail('should fail when release attestation asset is missing'),
      }),
      /windshare-release-v0\.1\.10\.attestation\.json/,
    );

    // Malformed attestation JSON aborts before spawning gh or extracting.
    const malformedOut = join(workDir, 'malformed-attestation');
    await assert.rejects(
      () => fetchAndExtractReleaseBundle({
        releaseRepo: DEFAULT_RELEASE_REPO,
        requestedVersion: 'v0.1.10',
        outDir: malformedOut,
        fetchImpl: makeFetch({ invalidAttestation: true }),
        spawnImpl: () => assert.fail('should reject malformed attestation JSON before spawning gh'),
      }),
      /Invalid Sigstore attestation bundle JSON/,
    );

    // Rejected attestation signature aborts before extracting the archive and cleans up temp files.
    const badSigOut = join(workDir, 'bad-signature');
    await assert.rejects(
      () => fetchAndExtractReleaseBundle({
        releaseRepo: DEFAULT_RELEASE_REPO,
        requestedVersion: 'v0.1.10',
        outDir: badSigOut,
        fetchImpl: makeFetch(),
        spawnImpl: () => ({ status: 1, stdout: '', stderr: 'invalid sigstore signature' }),
      }),
      /invalid sigstore signature/,
    );
    assert.deepEqual(await readdir(badSigOut), []);
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});
