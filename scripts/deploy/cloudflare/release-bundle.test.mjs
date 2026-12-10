import assert from 'node:assert/strict';
import { cp, mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  BUNDLE_HOST_FILES,
  BUNDLE_RUNTIME_SCRIPTS,
  packageCloudflareBundle,
} from './bundle.mjs';
import {
  buildReleaseRecord,
  FRONTEND_DEPLOYMENT,
  FULL_DEPLOYMENT,
  RELEASE_BINDING,
  RELAY_ONLY_DEPLOYMENT,
  SOURCE_MAIN,
  SOURCE_RELEASE,
} from './configuration.mjs';
import {
  DEFAULT_RELEASE_REPO,
  downloadReleaseAsset,
  fetchAndExtractReleaseBundle,
  parseBundleChecksum,
  planDeployment,
  resolveDeployIntent,
  resolveReleaseAssets,
} from './release-bundle.mjs';

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');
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

test('resolveDeployIntent defaults to release for both manual and automatic runs and rejects invalid combinations', () => {
  assert.deepEqual(resolveDeployIntent({ eventName: 'workflow_dispatch', env: {} }), {
    mode: FULL_DEPLOYMENT,
    source: SOURCE_RELEASE,
    requestedVersion: null,
    releaseRepo: DEFAULT_RELEASE_REPO,
  });
  // Manual dispatch honors its explicit source choice even if CLOUDFLARE_DEPLOY_CHANNEL=main is set.
  assert.equal(
    resolveDeployIntent({
      eventName: 'workflow_dispatch',
      inputSource: 'release',
      env: { CLOUDFLARE_DEPLOY_CHANNEL: 'main' },
    }).source,
    SOURCE_RELEASE,
  );
  assert.equal(
    resolveDeployIntent({ eventName: 'push', env: { CLOUDFLARE_DEPLOY_CHANNEL: 'main' } }).source,
    SOURCE_MAIN,
  );
  assert.equal(
    resolveDeployIntent({ eventName: 'workflow_dispatch', inputSource: 'release', inputVersion: 'v0.1.10', env: {} }).requestedVersion,
    'v0.1.10',
  );
  assert.equal(
    resolveDeployIntent({ eventName: 'push', env: { CLOUDFLARE_RELEASE_REPO: 'custom-org/windshare-fork' } }).releaseRepo,
    'custom-org/windshare-fork',
  );

  assert.throws(() => resolveDeployIntent({ eventName: 'workflow_dispatch', inputSource: 'main', inputVersion: 'v0.1.10', env: {} }), /only supported when source is release/);
  assert.throws(() => resolveDeployIntent({ eventName: 'workflow_dispatch', inputSource: 'release', inputVersion: 'v01.0.0', env: {} }), /Invalid release version/);
  assert.throws(() => resolveDeployIntent({ eventName: 'push', env: { CLOUDFLARE_DEPLOY_CHANNEL: 'nightly' } }), /release or main/);
  assert.throws(() => resolveDeployIntent({ eventName: 'push', env: { CLOUDFLARE_RELEASE_REPO: 'not-a-repo' } }), /CLOUDFLARE_RELEASE_REPO/);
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

test('planDeployment skips automatic push when latest release and mode are already live, but always runs manual dispatch', async () => {
  const fetchRelease = async () => new Response(JSON.stringify(releasePayload('v0.1.10', standardAssets('v0.1.10'))), { status: 200 });
  const deployedRecord = buildReleaseRecord({
    source: SOURCE_RELEASE,
    version: 'v0.1.10',
    revision: validCommit,
    mode: FULL_DEPLOYMENT,
  });
  let settingsCalls = 0;
  const createClient = () => ({
    settings: async () => {
      settingsCalls += 1;
      return { bindings: [{ name: RELEASE_BINDING, type: 'plain_text', text: JSON.stringify(deployedRecord) }] };
    },
  });

  const skipped = await planDeployment({
    eventName: 'push',
    env: baseEnv,
    fetchImpl: fetchRelease,
    createCloudflareClient: createClient,
  });
  assert.equal(skipped.shouldDeploy, false);
  assert.equal(skipped.version, 'v0.1.10');
  assert.equal(skipped.reason, 'already_deployed');
  assert.equal(settingsCalls, 1);

  // Mode change on automatic push must deploy even for the same release tag.
  const modeChanged = await planDeployment({
    eventName: 'push',
    env: { ...baseEnv, CLOUDFLARE_DEPLOYMENT_MODE: RELAY_ONLY_DEPLOYMENT },
    fetchImpl: fetchRelease,
    createCloudflareClient: createClient,
  });
  assert.equal(modeChanged.shouldDeploy, true);
  assert.equal(modeChanged.mode, RELAY_ONLY_DEPLOYMENT);

  // Manual dispatch never skips even if the Worker is already running the same version.
  const manual = await planDeployment({
    eventName: 'workflow_dispatch',
    inputSource: 'release',
    env: baseEnv,
    fetchImpl: fetchRelease,
    createCloudflareClient: () => assert.fail('manual dispatch should not query settings to skip'),
  });
  assert.equal(manual.shouldDeploy, true);
  assert.equal(manual.reason, 'manual_dispatch');

  // Main channel skips GitHub Release resolution altogether.
  const mainPlan = await planDeployment({
    eventName: 'workflow_dispatch',
    inputSource: 'main',
    env: { CLOUDFLARE_API_TOKEN: 'cf-token', CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32), CLOUDFLARE_WORKER_NAME: 'fe', CLOUDFLARE_DEPLOYMENT_MODE: FRONTEND_DEPLOYMENT },
    fetchImpl: () => assert.fail('main source should not query GitHub releases'),
  });
  assert.equal(mainPlan.source, SOURCE_MAIN);
  assert.equal(mainPlan.shouldDeploy, true);

  // Missing Cloudflare API token fails fast in planDeployment.
  await assert.rejects(
    () => planDeployment({ eventName: 'workflow_dispatch', inputSource: 'main', env: { ...baseEnv, CLOUDFLARE_API_TOKEN: '' } }),
    /CLOUDFLARE_API_TOKEN/,
  );
});

test('fetchAndExtractReleaseBundle verifies SHA-256 against SHA256SUMS and rejects tampered archives', async () => {
  const workDir = await mkdtemp(join(tmpdir(), 'windshare-cf-fetch-test-'));
  try {
    const repoDir = join(workDir, 'repo');
    const scriptsDst = join(repoDir, 'scripts/deploy/cloudflare');
    const hostDst = join(repoDir, 'relay-rust/crates/relay-cloudflare');
    await mkdir(scriptsDst, { recursive: true });
    await mkdir(join(hostDst, 'build'), { recursive: true });
    await mkdir(join(repoDir, 'web/dist'), { recursive: true });
    for (const script of BUNDLE_RUNTIME_SCRIPTS) {
      await cp(join(repositoryRoot, 'scripts/deploy/cloudflare', script), join(scriptsDst, script));
    }
    for (const file of BUNDLE_HOST_FILES) {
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
    const archiveBytes = await (await import('node:fs/promises')).readFile(packaged.archivePath);
    const checksumsText = `${packaged.sha256}  ${packaged.archiveName}\n`;
    assert.equal(parseBundleChecksum(checksumsText, packaged.archiveName), packaged.sha256);

    const makeFetch = ({ tamperArchive = false } = {}) => async url => {
      if (url.endsWith('/releases/tags/v0.1.10')) {
        return new Response(JSON.stringify(releasePayload('v0.1.10', standardAssets('v0.1.10'))), { status: 200 });
      }
      if (url.endsWith('/SHA256SUMS') || url.endsWith('/assets/10')) {
        return new Response(checksumsText, { status: 200 });
      }
      if (url.endsWith(`/${packaged.archiveName}`) || url.endsWith('/assets/11')) {
        const payload = tamperArchive ? Buffer.concat([archiveBytes, Buffer.from('x')]) : archiveBytes;
        return new Response(payload, { status: 200 });
      }
      return new Response('unexpected url ' + url, { status: 404 });
    };

    const fetched = await fetchAndExtractReleaseBundle({
      releaseRepo: DEFAULT_RELEASE_REPO,
      version: 'v0.1.10',
      outDir: join(workDir, 'extracted'),
      fetchImpl: makeFetch(),
    });
    assert.equal(fetched.version, 'v0.1.10');
    assert.equal(fetched.revision, validCommit);
    assert.equal(fetched.sha256, packaged.sha256);

    await assert.rejects(
      () => fetchAndExtractReleaseBundle({
        releaseRepo: DEFAULT_RELEASE_REPO,
        version: 'v0.1.10',
        outDir: join(workDir, 'tampered'),
        fetchImpl: makeFetch({ tamperArchive: true }),
      }),
      /SHA-256 mismatch/,
    );
  } finally {
    await rm(workDir, { recursive: true, force: true });
  }
});
