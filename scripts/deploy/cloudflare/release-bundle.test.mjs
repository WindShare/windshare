import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { cp, mkdir, mkdtemp, readdir, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  BUNDLE_FRONTEND_FILES,
  BUNDLE_RELAY_FILES,
  packageCloudflareBundle,
} from './bundle.mjs';
import {
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELAY_ONLY_DEPLOYMENT,
} from './configuration.mjs';
import {
  attestationCommandEnv,
  DEFAULT_RELEASE_REPO,
  DEFAULT_RELEASE_SOURCE_REF,
  downloadReleaseAsset,
  fetchAndExtractReleaseBundle,
  fetchReleaseAttestationBundles,
  parseBundleChecksum,
  RELEASE_SIGNER_WORKFLOW_PATH,
  resolveReleaseAssets,
  validateDeploymentInputs,
  validateMainDeployInputs,
  validateReleaseRepo,
  verifyReleaseAttestation,
} from './release-bundle.mjs';

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');
const releaseBundleScript = join(repositoryRoot, 'scripts/deploy/cloudflare/release-bundle.mjs');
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
  ];
}

test('validateReleaseRepo and validateDeploymentInputs check repo format, modes, TURN, and secrets', () => {
  assert.equal(validateReleaseRepo(''), DEFAULT_RELEASE_REPO);
  assert.equal(validateReleaseRepo('custom-org/windshare-fork'), 'custom-org/windshare-fork');
  assert.throws(() => validateReleaseRepo('not-a-repo'), /CLOUDFLARE_RELEASE_REPO/);

  assert.equal(validateDeploymentInputs(baseEnv).mode, FULL_DEPLOYMENT);
  assert.equal(
    validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_DEPLOYMENT_MODE: RELAY_ONLY_DEPLOYMENT }).mode,
    RELAY_ONLY_DEPLOYMENT,
  );
  assert.equal(
    validateDeploymentInputs({
      CLOUDFLARE_API_TOKEN: 'cf-token',
      CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32),
      CLOUDFLARE_WORKER_NAME: 'fe',
      CLOUDFLARE_DEPLOYMENT_MODE: FRONTEND_DEPLOYMENT,
    }).mode,
    FRONTEND_DEPLOYMENT,
  );

  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_API_TOKEN: '' }), /CLOUDFLARE_API_TOKEN/);
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_DEPLOYMENT_MODE: 'invalid' }), /CLOUDFLARE_DEPLOYMENT_MODE/);
  assert.throws(() => validateDeploymentInputs({ ...baseEnv, CLOUDFLARE_TURN_ENABLED: 'maybe' }), /CLOUDFLARE_TURN_ENABLED/);
});

test('validateMainDeployInputs rejects any non-empty version (including whitespace) before main deployment', () => {
  assert.equal(validateMainDeployInputs({ inputVersion: '', env: baseEnv }).mode, FULL_DEPLOYMENT);
  assert.throws(
    () => validateMainDeployInputs({ inputVersion: 'v0.1.10', env: baseEnv }),
    /only supported when source is release/,
  );
  // Whitespace-only inputVersion triggers the workflow's `inputs.version != ''` verify-skip guard,
  // so validation must reject it strictly rather than trimming it to empty.
  assert.throws(
    () => validateMainDeployInputs({ inputVersion: '   ', env: baseEnv }),
    /only supported when source is release/,
  );
});

test('CLI subcommands validate-main and fetch --validate-inputs fail fast before network requests', () => {
  const rejectedVersion = spawnSync(process.execPath, [releaseBundleScript, 'validate-main'], {
    encoding: 'utf8',
    windowsHide: true,
    env: { ...process.env, ...baseEnv, INPUT_VERSION: 'v0.1.10' },
  });
  assert.equal(rejectedVersion.status, 1);
  assert.match(rejectedVersion.stderr, /only supported when source is release/);

  const validMain = spawnSync(process.execPath, [releaseBundleScript, 'validate-main'], {
    encoding: 'utf8',
    windowsHide: true,
    env: { ...process.env, ...baseEnv, INPUT_VERSION: '' },
  });
  assert.equal(validMain.status, 0, validMain.stderr);

  const missingTokenFetch = spawnSync(process.execPath, [
    releaseBundleScript,
    'fetch',
    '--validate-inputs',
    '--out',
    join(tmpdir(), 'windshare-cf-unused'),
  ], {
    encoding: 'utf8',
    windowsHide: true,
    env: { ...process.env, ...baseEnv, CLOUDFLARE_API_TOKEN: '' },
  });
  assert.equal(missingTokenFetch.status, 1);
  assert.match(missingTokenFetch.stderr, /CLOUDFLARE_API_TOKEN/);
});

test('resolveReleaseAssets requires both the Cloudflare bundle and SHA256SUMS and rejects drafts or prereleases', async () => {
  const fetchMissingBundle = async () => new Response(JSON.stringify(releasePayload('v0.1.9', [
    { name: 'SHA256SUMS', url: 'https://api.github.com/repos/WindShare/windshare/releases/assets/1', browser_download_url: 'https://github.com/WindShare/windshare/releases/download/v0.1.9/SHA256SUMS' },
  ])), { status: 200 });
  await assert.rejects(
    () => resolveReleaseAssets({ releaseRepo: DEFAULT_RELEASE_REPO, fetchImpl: fetchMissingBundle }),
    /does not include windshare-cloudflare-v0\.1\.9\.tar\.gz/,
  );

  const fetchPrerelease = async () => new Response(JSON.stringify({
    ...releasePayload('v0.2.0', standardAssets('v0.2.0')),
    prerelease: true,
  }), { status: 200 });
  await assert.rejects(
    () => resolveReleaseAssets({ releaseRepo: DEFAULT_RELEASE_REPO, fetchImpl: fetchPrerelease }),
    /prerelease/,
  );

  const fetchNotFound = async () => new Response('not found', { status: 404 });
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

test('fetchReleaseAttestationBundles falls back to unauthenticated public read on cross-repo 403 and rejects missing attestations', async () => {
  const seenAuth = [];
  const sampleBundle = { mediaType: 'application/vnd.dev.sigstore.bundle+json;version=0.2', dsseEnvelope: {} };
  const fetchFallback = async (_url, init) => {
    seenAuth.push(init.headers.Authorization ?? null);
    if (init.headers.Authorization) {
      return new Response('Resource not accessible by integration', { status: 403 });
    }
    return new Response(JSON.stringify({ attestations: [{ bundle: sampleBundle }] }), { status: 200 });
  };

  const bundles = await fetchReleaseAttestationBundles({
    releaseRepo: DEFAULT_RELEASE_REPO,
    sha256: 'a'.repeat(64),
    token: 'ghs_fork_scoped_token',
    fetchImpl: fetchFallback,
  });
  assert.deepEqual(seenAuth, ['Bearer ghs_fork_scoped_token', null]);
  assert.deepEqual(bundles, [sampleBundle]);

  await assert.rejects(
    () => fetchReleaseAttestationBundles({
      releaseRepo: DEFAULT_RELEASE_REPO,
      sha256: 'b'.repeat(64),
      fetchImpl: async () => new Response(JSON.stringify({ attestations: [] }), { status: 200 }),
    }),
    /No GitHub build provenance attestation/,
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
    bundlePath: '/tmp/bundle.tar.gz.attestation.jsonl',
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
    '/tmp/bundle.tar.gz.attestation.jsonl',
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
    bundlePath: '/tmp/bundle.tar.gz.attestation.jsonl',
    releaseRepo: 'alice/windshare',
    spawnImpl: fakeSpawn,
    env: { PATH: '/usr/bin' },
  });
  assert.equal(customFork.signerWorkflow, `alice/windshare/${RELEASE_SIGNER_WORKFLOW_PATH}`);
  assert.equal(calls[1].args.includes('--source-ref'), false);

  assert.throws(
    () => verifyReleaseAttestation({
      archivePath: '/tmp/bundle.tar.gz',
      bundlePath: '/tmp/bundle.tar.gz.attestation.jsonl',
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
    const scriptsDst = join(repoDir, 'scripts/deploy/cloudflare');
    const hostDst = join(repoDir, 'relay-rust/crates/relay-cloudflare');
    await mkdir(scriptsDst, { recursive: true });
    await mkdir(join(hostDst, 'build'), { recursive: true });
    await mkdir(join(repoDir, 'web/dist'), { recursive: true });
    for (const file of BUNDLE_FRONTEND_FILES) {
      await cp(join(repositoryRoot, 'scripts/deploy/cloudflare', file), join(scriptsDst, file));
    }
    for (const file of BUNDLE_RELAY_FILES) {
      await cp(join(repositoryRoot, 'relay-rust/crates/relay-cloudflare', file), join(hostDst, file));
    }
    await writeFile(join(hostDst, 'build/index.js'), 'export default class {}\n', 'utf8');
    await writeFile(join(hostDst, 'build/index_bg.wasm'), Buffer.from([0x00, 0x61, 0x73, 0x6d]), 'binary');
    await writeFile(join(hostDst, 'build/package.json'), '{"type":"module"}\n', 'utf8');
    await writeFile(join(repoDir, 'web/dist/index.html'), '<!doctype html>\n', 'utf8');

    const packaged = await packageCloudflareBundle({
      repositoryRoot: repoDir,
      outDir: join(workDir, 'packaged'),
      version: 'v0.1.10',
      commitSha: validCommit,
    });
    const archiveBytes = await readFile(packaged.archivePath);
    const checksumsText = `${packaged.sha256}  ${packaged.archiveName}\n`;
    assert.equal(parseBundleChecksum(checksumsText, packaged.archiveName), packaged.sha256);

    const sampleAttestation = { mediaType: 'application/vnd.dev.sigstore.bundle+json;version=0.2', dsseEnvelope: {} };
    const makeFetch = ({ tamperArchive = false, omitAttestation = false, metadataCalls = [] } = {}) => async url => {
      if (url.endsWith('/releases/latest') || url.endsWith('/releases/tags/v0.1.10')) {
        metadataCalls.push(url);
        return new Response(JSON.stringify(releasePayload('v0.1.10', standardAssets('v0.1.10'))), { status: 200 });
      }
      if (url.endsWith('/SHA256SUMS') || url.endsWith('/assets/10')) {
        return new Response(checksumsText, { status: 200 });
      }
      if (url.endsWith(`/${packaged.archiveName}`) || url.endsWith('/assets/11')) {
        const payload = tamperArchive ? Buffer.concat([archiveBytes, Buffer.from('x')]) : archiveBytes;
        return new Response(payload, { status: 200 });
      }
      if (url.includes(`/attestations/sha256:${packaged.sha256}`)) {
        if (omitAttestation) return new Response(JSON.stringify({ attestations: [] }), { status: 200 });
        return new Response(JSON.stringify({ attestations: [{ bundle: sampleAttestation }] }), { status: 200 });
      }
      return new Response('unexpected url ' + url, { status: 404 });
    };

    const verifiedSpawn = (program, args) => {
      assert.equal(program, 'gh');
      assert.equal(args[0], 'attestation');
      assert.equal(args[1], 'verify');
      return { status: 0, stdout: 'Verified\n', stderr: '' };
    };

    // Omitting requestedVersion resolves /releases/latest in a single metadata request and verifies attestation.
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

    // SHA-256 mismatch aborts before attestation lookup or extraction.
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

    // Missing attestation aborts before extracting the archive and leaves outDir clean.
    const unattestedOut = join(workDir, 'unattested');
    await assert.rejects(
      () => fetchAndExtractReleaseBundle({
        releaseRepo: DEFAULT_RELEASE_REPO,
        requestedVersion: 'v0.1.10',
        outDir: unattestedOut,
        fetchImpl: makeFetch({ omitAttestation: true }),
        spawnImpl: () => assert.fail('should fail when no attestation exists'),
      }),
      /No GitHub build provenance attestation/,
    );
    assert.deepEqual(await readdir(unattestedOut), []);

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
