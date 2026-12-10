import { createHash } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { appendFile, mkdir, rm, writeFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  bundleArchiveName,
  extractVerifiedBundle,
  RELEASE_VERSION_PATTERN,
  sha256File,
  validateReleaseVersion,
} from './bundle.mjs';
import { cloudflareClient } from './cloudflare.mjs';
import {
  FRONTEND_DEPLOYMENT,
  isReleaseAlreadyDeployed,
  managedTURNEnabled,
  readDeploymentMode,
  SOURCE_MAIN,
  SOURCE_RELEASE,
  validateDeploymentSource,
} from './configuration.mjs';
import { readInputs } from './deployment.mjs';
import { readFrontendInputs } from './frontend.mjs';
import { parseChecksumsFile } from './release-downloads.mjs';
import { deploymentReporter } from './reporting.mjs';

export const DEFAULT_RELEASE_REPO = 'WindShare/windshare';
export const GITHUB_API_BASE = 'https://api.github.com';

const GITHUB_REPO_PATTERN = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;
function isAllowedDownloadHost(hostname) {
  return hostname === 'api.github.com' || hostname === 'github.com' || hostname.endsWith('.githubusercontent.com');
}
const REQUEST_TIMEOUT_MS = 30_000;
const DOWNLOAD_TIMEOUT_MS = 120_000;
const MAX_REDIRECTS = 5;
const MAX_CHECKSUMS_BYTES = 1024 * 1024;
const MAX_BUNDLE_BYTES = 64 * 1024 * 1024;
const CHECKSUMS_ASSET_NAME = 'SHA256SUMS';
const USER_AGENT = 'windshare-cloudflare-deploy';

export function validateReleaseRepo(repo) {
  const value = (repo ?? '').trim() || DEFAULT_RELEASE_REPO;
  if (!GITHUB_REPO_PATTERN.test(value)) {
    throw new Error(`CLOUDFLARE_RELEASE_REPO must match <owner>/<repo> (got: ${value}).`);
  }
  return value;
}

export function resolveDeployIntent({ eventName, inputSource = '', inputVersion = '', env = {} }) {
  const mode = readDeploymentMode(env);
  const releaseRepo = validateReleaseRepo(env.CLOUDFLARE_RELEASE_REPO);
  const rawSource = eventName === 'workflow_dispatch'
    ? (inputSource || SOURCE_RELEASE).trim()
    : ((env.CLOUDFLARE_DEPLOY_CHANNEL || SOURCE_RELEASE).trim());
  const source = validateDeploymentSource(rawSource);
  const requestedVersion = (inputVersion ?? '').trim();
  if (requestedVersion) {
    if (source !== SOURCE_RELEASE) {
      throw new Error('The version input is only supported when source is release.');
    }
    validateReleaseVersion(requestedVersion);
  }
  return { mode, source, requestedVersion: requestedVersion || null, releaseRepo };
}

function githubApiHeaders(token, accept = 'application/vnd.github+json') {
  return {
    Accept: accept,
    'User-Agent': USER_AGENT,
    'X-GitHub-Api-Version': '2022-11-28',
    ...(token ? { Authorization: `Bearer ${token}` } : {}),
  };
}

export async function resolveReleaseAssets({ releaseRepo, requestedVersion = null, token = '', fetchImpl = fetch }) {
  const repo = validateReleaseRepo(releaseRepo);
  if (requestedVersion !== null) validateReleaseVersion(requestedVersion);
  const endpoint = requestedVersion
    ? `${GITHUB_API_BASE}/repos/${repo}/releases/tags/${encodeURIComponent(requestedVersion)}`
    : `${GITHUB_API_BASE}/repos/${repo}/releases/latest`;

  const response = await fetchImpl(endpoint, {
    headers: githubApiHeaders(token),
    signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
    redirect: 'error',
  });
  if (response.status === 404) {
    throw new Error(requestedVersion
      ? `Release ${requestedVersion} was not found in ${repo}.`
      : `No published release was found in ${repo}. Select source=main to deploy from the default branch.`);
  }
  if (!response.ok) {
    throw new Error(`Failed to query GitHub release metadata from ${repo} (HTTP ${response.status}).`);
  }
  const release = await response.json();
  if (release?.draft === true) {
    throw new Error(`Release ${release.tag_name ?? requestedVersion ?? 'latest'} in ${repo} is a draft and cannot be deployed.`);
  }
  if (!requestedVersion && release?.prerelease === true) {
    throw new Error(`Latest release ${release.tag_name ?? ''} in ${repo} is a prerelease; specify an explicit version or source=main.`);
  }
  const version = release?.tag_name;
  if (typeof version !== 'string' || !RELEASE_VERSION_PATTERN.test(version)) {
    throw new Error(`Release tag from ${repo} is not a canonical vX.Y.Z version: ${JSON.stringify(version)}`);
  }
  if (requestedVersion && version !== requestedVersion) {
    throw new Error(`GitHub returned release ${version} for requested tag ${requestedVersion}.`);
  }

  const assets = Array.isArray(release.assets) ? release.assets : [];
  const archiveName = bundleArchiveName(version);
  const checksumsAsset = assets.find(asset => asset?.name === CHECKSUMS_ASSET_NAME);
  const archiveAsset = assets.find(asset => asset?.name === archiveName);
  if (!checksumsAsset || !archiveAsset) {
    throw new Error(
      `Release ${version} in ${repo} does not include ${archiveName} and ${CHECKSUMS_ASSET_NAME}. ` +
      'Select source=main (or set CLOUDFLARE_DEPLOY_CHANNEL=main) until a release with the Cloudflare bundle is published.',
    );
  }
  return {
    version,
    archiveName,
    archiveAsset: { name: archiveAsset.name, url: archiveAsset.url, browserDownloadUrl: archiveAsset.browser_download_url },
    checksumsAsset: { name: checksumsAsset.name, url: checksumsAsset.url, browserDownloadUrl: checksumsAsset.browser_download_url },
    releaseUrl: release.html_url ?? '',
  };
}

export function parseBundleChecksum(checksumsText, archiveName) {
  const entries = parseChecksumsFile(checksumsText);
  const match = entries.find(entry => entry.filename === archiveName);
  if (!match) {
    throw new Error(`${CHECKSUMS_ASSET_NAME} does not contain an entry for ${archiveName}.`);
  }
  return match.sha256;
}

function assertAllowedDownloadUrl(rawUrl) {
  let parsed;
  try {
    parsed = new URL(rawUrl);
  } catch {
    throw new Error(`Invalid download URL: ${rawUrl}`);
  }
  if (parsed.protocol !== 'https:' || !isAllowedDownloadHost(parsed.hostname)) {
    throw new Error(`Refusing download from unexpected host: ${parsed.origin}`);
  }
  return parsed;
}

async function readBoundedBytes(response, maxBytes, label) {
  const declared = Number(response.headers.get('content-length'));
  if (Number.isFinite(declared) && declared > maxBytes) {
    await response.body?.cancel();
    throw new Error(`${label} exceeds size limit (${maxBytes} bytes).`);
  }
  if (!response.body) {
    const data = new Uint8Array(await response.arrayBuffer());
    if (data.byteLength > maxBytes) throw new Error(`${label} exceeds size limit (${maxBytes} bytes).`);
    return data;
  }
  const reader = response.body.getReader();
  const chunks = [];
  let total = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        throw new Error(`${label} exceeds size limit (${maxBytes} bytes).`);
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  const merged = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    merged.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return merged;
}

export async function downloadReleaseAsset(asset, { token = '', maxBytes, fetchImpl = fetch }) {
  // Use the GitHub API asset endpoint when a token is provided so private release
  // mirrors work too, then drop Authorization before following any redirect to CDN.
  let currentUrl = token && asset.url ? asset.url : asset.browserDownloadUrl;
  let sendAuth = Boolean(token && asset.url);

  for (let hop = 0; hop <= MAX_REDIRECTS; hop += 1) {
    const parsed = assertAllowedDownloadUrl(currentUrl);
    const headers = parsed.hostname === 'api.github.com' && sendAuth
      ? githubApiHeaders(token, 'application/octet-stream')
      : { 'User-Agent': USER_AGENT };
    const response = await fetchImpl(parsed.toString(), {
      headers,
      signal: AbortSignal.timeout(DOWNLOAD_TIMEOUT_MS),
      redirect: 'manual',
    });
    if ([301, 302, 303, 307, 308].includes(response.status)) {
      await response.body?.cancel();
      const location = response.headers.get('location');
      if (!location) throw new Error(`Redirect missing Location header while downloading ${asset.name}.`);
      currentUrl = new URL(location, parsed).toString();
      sendAuth = false;
      continue;
    }
    if (!response.ok) {
      await response.body?.cancel();
      throw new Error(`Failed to download ${asset.name} (HTTP ${response.status}).`);
    }
    return readBoundedBytes(response, maxBytes, asset.name);
  }
  throw new Error(`Too many redirects while downloading ${asset.name}.`);
}

export async function planDeployment({
  eventName,
  inputSource = '',
  inputVersion = '',
  env = {},
  token = '',
  fetchImpl = fetch,
  createCloudflareClient = cloudflareClient,
  reporter,
}) {
  const intent = resolveDeployIntent({ eventName, inputSource, inputVersion, env });
  const inputs = intent.mode === FRONTEND_DEPLOYMENT ? readFrontendInputs(env) : readInputs(env);
  if (intent.mode !== FRONTEND_DEPLOYMENT) managedTURNEnabled(env);
  if (!env.CLOUDFLARE_API_TOKEN?.trim()) {
    throw new Error('Set the CLOUDFLARE_API_TOKEN repository secret.');
  }
  reporter?.protect(inputs);

  if (intent.source === SOURCE_MAIN) {
    reporter?.log('deployment_planned', { source: SOURCE_MAIN, reason: 'main_source' });
    return {
      source: SOURCE_MAIN,
      version: '',
      mode: intent.mode,
      releaseRepo: intent.releaseRepo,
      shouldDeploy: true,
      reason: 'main_source',
    };
  }

  const release = await resolveReleaseAssets({
    releaseRepo: intent.releaseRepo,
    requestedVersion: intent.requestedVersion,
    token,
    fetchImpl,
  });

  if (eventName === 'push') {
    const client = createCloudflareClient({
      accountId: inputs.accountId,
      workerName: inputs.workerName,
      apiToken: env.CLOUDFLARE_API_TOKEN,
    });
    const settings = await client.settings();
    if (isReleaseAlreadyDeployed(settings, { version: release.version, mode: intent.mode })) {
      reporter?.log('release_already_deployed', { source: SOURCE_RELEASE, version: release.version, reason: 'already_deployed' });
      return {
        source: SOURCE_RELEASE,
        version: release.version,
        mode: intent.mode,
        releaseRepo: intent.releaseRepo,
        shouldDeploy: false,
        reason: 'already_deployed',
      };
    }
  }

  const reason = eventName === 'push' ? 'release_update' : 'manual_dispatch';
  reporter?.log('deployment_planned', { source: SOURCE_RELEASE, version: release.version, reason });
  return {
    source: SOURCE_RELEASE,
    version: release.version,
    mode: intent.mode,
    releaseRepo: intent.releaseRepo,
    shouldDeploy: true,
    reason,
  };
}

export async function fetchAndExtractReleaseBundle({
  releaseRepo,
  version,
  outDir,
  token = '',
  fetchImpl = fetch,
}) {
  validateReleaseVersion(version);
  const release = await resolveReleaseAssets({ releaseRepo, requestedVersion: version, token, fetchImpl });
  const checksumsBytes = await downloadReleaseAsset(release.checksumsAsset, {
    token,
    maxBytes: MAX_CHECKSUMS_BYTES,
    fetchImpl,
  });
  const expectedSha256 = parseBundleChecksum(new TextDecoder('utf-8', { fatal: true }).decode(checksumsBytes), release.archiveName);
  const archiveBytes = await downloadReleaseAsset(release.archiveAsset, {
    token,
    maxBytes: MAX_BUNDLE_BYTES,
    fetchImpl,
  });
  const actualSha256 = createHash('sha256').update(archiveBytes).digest('hex');
  if (actualSha256 !== expectedSha256) {
    throw new Error(`SHA-256 mismatch for ${release.archiveName}: expected ${expectedSha256}, got ${actualSha256}.`);
  }

  await mkdir(outDir, { recursive: true });
  const archivePath = join(outDir, release.archiveName);
  await writeFile(archivePath, archiveBytes);
  try {
    const { bundleDir, manifest } = await extractVerifiedBundle({
      archivePath,
      expectedVersion: release.version,
      destinationDir: outDir,
    });
    const lockSha256 = await sha256File(join(bundleDir, 'relay-rust/crates/relay-cloudflare/package-lock.json'));
    return {
      bundleDir,
      version: manifest.version,
      revision: manifest.revision,
      sha256: actualSha256,
      lockSha256,
    };
  } finally {
    await rm(archivePath, { force: true });
  }
}

async function writeGithubOutputs(values) {
  const outputPath = process.env.GITHUB_OUTPUT;
  if (!outputPath) return;
  const lines = Object.entries(values).map(([key, value]) => {
    const text = String(value);
    if (/[\r\n]/.test(text)) throw new Error(`Invalid multiline GitHub output value for ${key}.`);
    return `${key}=${text}\n`;
  }).join('');
  await appendFile(outputPath, lines, 'utf8');
}

function parseFlags(argv) {
  const flags = {};
  for (let index = 0; index < argv.length; index += 1) {
    const key = argv[index];
    if (!key.startsWith('--')) throw new Error(`Unexpected positional argument: ${key}`);
    const value = argv[index + 1];
    if (value === undefined || value.startsWith('--')) throw new Error(`Missing value for ${key}`);
    flags[key.slice(2)] = value;
    index += 1;
  }
  return flags;
}

function isDirectEntrypoint() {
  if (!process.argv[1]) return false;
  try {
    return realpathSync(resolve(process.argv[1])) === realpathSync(fileURLToPath(import.meta.url));
  } catch {
    return false;
  }
}

if (isDirectEntrypoint()) {
  const [command, ...rest] = process.argv.slice(2);
  const githubActions = process.env.GITHUB_ACTIONS === 'true';
  const operationId = process.env.GITHUB_RUN_ID ?? 'local';
  const token = process.env.GH_TOKEN || process.env.GITHUB_TOKEN || '';

  try {
    const flags = parseFlags(rest);
    if (command === 'plan') {
      const mode = readDeploymentMode(process.env);
      const reporter = deploymentReporter({ githubActions, operationId, mode });
      const plan = await planDeployment({
        eventName: process.env.GITHUB_EVENT_NAME ?? 'workflow_dispatch',
        inputSource: process.env.INPUT_SOURCE ?? '',
        inputVersion: process.env.INPUT_VERSION ?? '',
        env: process.env,
        token,
        reporter,
      });
      await writeGithubOutputs({
        source: plan.source,
        version: plan.version,
        mode: plan.mode,
        release_repo: plan.releaseRepo,
        should_deploy: String(plan.shouldDeploy),
      });
      if (!plan.shouldDeploy && process.env.GITHUB_STEP_SUMMARY) {
        const summary = [
          '### Private relay already up to date',
          '',
          `Mode: ${plan.mode}`,
          '',
          `Version: ${plan.version}`,
          '',
          'Automatic deployment skipped because the Worker is already running the latest published release. Run this workflow manually to force a redeployment.',
          '',
        ].join('\n');
        await appendFile(process.env.GITHUB_STEP_SUMMARY, summary, 'utf8');
      }
    } else if (command === 'fetch') {
      const fetched = await fetchAndExtractReleaseBundle({
        releaseRepo: flags.repo || DEFAULT_RELEASE_REPO,
        version: flags.version,
        outDir: resolve(flags.out ?? ''),
        token,
      });
      await writeGithubOutputs({
        bundle_dir: fetched.bundleDir,
        version: fetched.version,
        revision: fetched.revision,
        lock_sha256: fetched.lockSha256,
      });
      console.log(JSON.stringify({
        event: 'cloudflare_release_bundle_ready',
        version: fetched.version,
        revision: fetched.revision,
        sha256: fetched.sha256,
      }));
    } else {
      throw new Error('Usage: release-bundle.mjs <plan|fetch> [--repo <owner/repo>] [--version <vX.Y.Z>] [--out <dir>]');
    }
  } catch (error) {
    console.error(JSON.stringify({
      event: command === 'fetch' ? 'release_bundle_fetch_failed' : 'deployment_plan_failed',
      operationId,
      message: error.message,
    }));
    process.exitCode = 1;
  }
}
