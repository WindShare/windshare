import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { appendFile, mkdir, rm, writeFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  bundleArchiveName,
  extractVerifiedBundle,
  RELEASE_VERSION_PATTERN,
  validateReleaseVersion,
} from './bundle.mjs';
import {
  FRONTEND_DEPLOYMENT,
  managedTURNEnabled,
  readDeploymentMode,
} from './configuration.mjs';
import { readInputs } from './deployment.mjs';
import { readFrontendInputs } from './frontend.mjs';
import { parseChecksumsFile } from './release-downloads.mjs';
import { deploymentReporter } from './reporting.mjs';

export const DEFAULT_RELEASE_REPO = 'WindShare/windshare';
export const DEFAULT_RELEASE_SOURCE_REF = 'refs/heads/main';
export const RELEASE_SIGNER_WORKFLOW_PATH = '.github/workflows/release.yml';
export const SLSA_PROVENANCE_PREDICATE_TYPE = 'https://slsa.dev/provenance/v1';
export const GITHUB_API_BASE = 'https://api.github.com';

const GITHUB_REPO_PATTERN = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;
function isAllowedDownloadHost(hostname) {
  return hostname === 'api.github.com' || hostname === 'github.com' || hostname.endsWith('.githubusercontent.com');
}
const REQUEST_TIMEOUT_MS = 30_000;
const DOWNLOAD_TIMEOUT_MS = 120_000;
const ATTESTATION_TIMEOUT_MS = 60_000;
const MAX_REDIRECTS = 5;
const MAX_CHECKSUMS_BYTES = 1024 * 1024;
const MAX_ATTESTATIONS_BYTES = 4 * 1024 * 1024;
const MAX_BUNDLE_BYTES = 64 * 1024 * 1024;
const CHECKSUMS_ASSET_NAME = 'SHA256SUMS';
const USER_AGENT = 'windshare-cloudflare-deploy';
const BOOLEAN_FLAGS = new Set(['validate-inputs']);

export function validateReleaseRepo(repo) {
  const value = (repo ?? '').trim() || DEFAULT_RELEASE_REPO;
  if (!GITHUB_REPO_PATTERN.test(value)) {
    throw new Error(`CLOUDFLARE_RELEASE_REPO must match <owner>/<repo> (got: ${value}).`);
  }
  return value;
}

export function validateDeploymentInputs(env = {}, { requireToken = true } = {}) {
  const mode = readDeploymentMode(env);
  const inputs = mode === FRONTEND_DEPLOYMENT ? readFrontendInputs(env) : readInputs(env);
  if (mode !== FRONTEND_DEPLOYMENT) managedTURNEnabled(env);
  if (requireToken && !env.CLOUDFLARE_API_TOKEN?.trim()) {
    throw new Error('Set the CLOUDFLARE_API_TOKEN repository secret.');
  }
  return { mode, inputs };
}

export function validateMainDeployInputs({ inputVersion = '', env = {} }) {
  // Reject any non-empty version string (including whitespace) so this matches the
  // workflow's `inputs.version != ''` verify-skip guard without ever bypassing verify.
  if (typeof inputVersion === 'string' ? inputVersion.length > 0 : Boolean(inputVersion)) {
    throw new Error('The version input is only supported when source is release.');
  }
  return validateDeploymentInputs(env);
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
      'Select source=main until a release with the Cloudflare bundle is published.',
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

export async function fetchReleaseAttestationBundles({
  releaseRepo,
  sha256,
  token = '',
  fetchImpl = fetch,
}) {
  const repo = validateReleaseRepo(releaseRepo);
  const endpoint = `${GITHUB_API_BASE}/repos/${repo}/attestations/sha256:${encodeURIComponent(sha256)}` +
    `?predicate_type=${encodeURIComponent(SLSA_PROVENANCE_PREDICATE_TYPE)}`;
  const request = authToken => fetchImpl(endpoint, {
    headers: githubApiHeaders(authToken),
    signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
    redirect: 'error',
  });

  let response = await request(token);
  // A fork's GITHUB_TOKEN is scoped to the fork repository and can receive
  // 401/403/404 when reading another public repository's attestations; retry
  // once without Authorization while cryptographic Sigstore verification still
  // binds the bundle to the repository, signer workflow, and runner identity.
  if (token && [401, 403, 404].includes(response.status)) {
    await response.body?.cancel();
    response = await request('');
  }
  if (response.status === 404) {
    await response.body?.cancel();
    throw new Error(`No GitHub build provenance attestation was found for sha256:${sha256} in ${repo}.`);
  }
  if (!response.ok) {
    await response.body?.cancel();
    throw new Error(`Failed to fetch GitHub build provenance attestations from ${repo} (HTTP ${response.status}).`);
  }
  const raw = await readBoundedBytes(response, MAX_ATTESTATIONS_BYTES, 'release attestations');
  let payload;
  try {
    payload = JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(raw));
  } catch {
    throw new Error(`Invalid GitHub attestation response JSON from ${repo}.`);
  }
  const bundles = Array.isArray(payload?.attestations)
    ? payload.attestations.map(entry => entry?.bundle).filter(bundle => bundle && typeof bundle === 'object')
    : [];
  if (bundles.length === 0) {
    throw new Error(`No GitHub build provenance attestation was found for sha256:${sha256} in ${repo}.`);
  }
  return bundles;
}

export function attestationCommandEnv(baseEnv = process.env) {
  // Offline bundle verification uses Sigstore's public-good trusted root and
  // needs neither Cloudflare secrets nor GitHub API tokens.
  const env = {};
  for (const [key, value] of Object.entries(baseEnv)) {
    if (value === undefined) continue;
    const upper = key.toUpperCase();
    if (
      upper.startsWith('CLOUDFLARE_') ||
      upper.startsWith('WINDSHARE_') ||
      upper === 'GH_TOKEN' ||
      upper === 'GITHUB_TOKEN'
    ) {
      continue;
    }
    env[key] = value;
  }
  return env;
}

export function verifyReleaseAttestation({
  archivePath,
  bundlePath,
  releaseRepo,
  spawnImpl = spawnSync,
  env = process.env,
}) {
  const repo = validateReleaseRepo(releaseRepo);
  const signerWorkflow = `${repo}/${RELEASE_SIGNER_WORKFLOW_PATH}`;
  const args = [
    'attestation',
    'verify',
    archivePath,
    '--bundle',
    bundlePath,
    '--repo',
    repo,
    '--signer-workflow',
    signerWorkflow,
    '--deny-self-hosted-runners',
  ];
  if (repo === DEFAULT_RELEASE_REPO) {
    args.push('--source-ref', DEFAULT_RELEASE_SOURCE_REF);
  }
  const result = spawnImpl('gh', args, {
    encoding: 'utf8',
    timeout: ATTESTATION_TIMEOUT_MS,
    windowsHide: true,
    env: attestationCommandEnv(env),
  });
  if (result.error || result.status !== 0) {
    const detail = result.error?.message || result.stderr?.trim() || result.stdout?.trim() || `exit ${result.status ?? 'unavailable'}`;
    throw new Error(
      `GitHub build provenance attestation verification failed for ${archivePath} (${signerWorkflow}): ${detail}`,
    );
  }
  return { repo, signerWorkflow };
}

async function verifyDownloadedReleaseAttestation({
  archivePath,
  attestationPath,
  releaseRepo,
  sha256,
  token = '',
  fetchImpl = fetch,
  spawnImpl = spawnSync,
}) {
  const bundles = await fetchReleaseAttestationBundles({ releaseRepo, sha256, token, fetchImpl });
  const jsonl = bundles.map(bundle => JSON.stringify(bundle)).join('\n') + '\n';
  await writeFile(attestationPath, jsonl, 'utf8');
  return verifyReleaseAttestation({
    archivePath,
    bundlePath: attestationPath,
    releaseRepo,
    spawnImpl,
  });
}

export async function fetchAndExtractReleaseBundle({
  releaseRepo = DEFAULT_RELEASE_REPO,
  requestedVersion = null,
  outDir,
  token = '',
  fetchImpl = fetch,
  spawnImpl = spawnSync,
  verifyAttestation = verifyDownloadedReleaseAttestation,
}) {
  if (!outDir || typeof outDir !== 'string' || !outDir.trim()) {
    throw new Error('Missing required output directory.');
  }
  const repo = validateReleaseRepo(releaseRepo);
  const normalizedVersion = typeof requestedVersion === 'string'
    ? (requestedVersion.trim() || null)
    : requestedVersion;
  const release = await resolveReleaseAssets({
    releaseRepo: repo,
    requestedVersion: normalizedVersion,
    token,
    fetchImpl,
  });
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
  const attestationPath = join(outDir, `${release.archiveName}.attestation.jsonl`);
  await writeFile(archivePath, archiveBytes);
  try {
    const attestation = await verifyAttestation({
      archivePath,
      attestationPath,
      releaseRepo: repo,
      sha256: actualSha256,
      token,
      fetchImpl,
      spawnImpl,
    });
    const { bundleDir, manifest } = await extractVerifiedBundle({
      archivePath,
      expectedVersion: release.version,
      destinationDir: outDir,
    });
    return {
      bundleDir,
      version: manifest.version,
      revision: manifest.revision,
      sha256: actualSha256,
      signerWorkflow: attestation.signerWorkflow,
    };
  } finally {
    await rm(archivePath, { force: true });
    await rm(attestationPath, { force: true });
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
    const name = key.slice(2);
    if (BOOLEAN_FLAGS.has(name)) {
      flags[name] = true;
      continue;
    }
    const value = argv[index + 1];
    if (value === undefined || value.startsWith('--')) throw new Error(`Missing value for ${key}`);
    flags[name] = value;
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
    if (command === 'validate-main') {
      const { mode, inputs } = validateMainDeployInputs({
        inputVersion: process.env.INPUT_VERSION ?? '',
        env: process.env,
      });
      const reporter = deploymentReporter({ githubActions, operationId, mode });
      reporter.protect(inputs);
      reporter.log('deployment_inputs_validated', { source: 'main' });
    } else if (command === 'fetch') {
      if (flags['validate-inputs']) {
        const { mode, inputs } = validateDeploymentInputs(process.env);
        const reporter = deploymentReporter({ githubActions, operationId, mode });
        reporter.protect(inputs);
      }
      if (!flags.out?.trim()) {
        throw new Error('Missing required --out directory.');
      }
      const fetched = await fetchAndExtractReleaseBundle({
        releaseRepo: flags.repo ?? process.env.CLOUDFLARE_RELEASE_REPO ?? DEFAULT_RELEASE_REPO,
        requestedVersion: flags.version ?? process.env.INPUT_VERSION ?? '',
        outDir: resolve(flags.out),
        token,
      });
      await writeGithubOutputs({
        bundle_dir: fetched.bundleDir,
        version: fetched.version,
        revision: fetched.revision,
      });
      console.log(JSON.stringify({
        event: 'cloudflare_release_bundle_ready',
        operationId,
        version: fetched.version,
        revision: fetched.revision,
        sha256: fetched.sha256,
        signerWorkflow: fetched.signerWorkflow,
      }));
    } else {
      throw new Error('Usage: release-bundle.mjs <fetch|validate-main> [--repo <owner/repo>] [--version <vX.Y.Z>] [--out <dir>] [--validate-inputs]');
    }
  } catch (error) {
    console.error(JSON.stringify({
      event: command === 'validate-main' ? 'deployment_inputs_invalid' : 'release_bundle_fetch_failed',
      operationId,
      message: error.message,
    }));
    process.exitCode = 1;
  }
}
