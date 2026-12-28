import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { mkdir, rm, writeFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';
import {
  bundleArchiveName,
  extractVerifiedBundle,
} from './bundle.mjs';
import {
  RELEASE_VERSION_PATTERN,
  validateReleaseVersion,
} from '../configuration.mjs';
import { writeGithubOutputs } from '../reporting.mjs';
import { parseChecksumsFile } from './downloads.mjs';

export const DEFAULT_RELEASE_REPO = 'WindShare/windshare';
export const DEFAULT_RELEASE_SOURCE_REF = 'refs/heads/main';
export const RELEASE_SIGNER_WORKFLOW_PATH = '.github/workflows/release.yml';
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

export function releaseAttestationAssetName(version) {
  validateReleaseVersion(version);
  return `windshare-release-${version}.attestation.json`;
}

export function validateReleaseRepo(repo) {
  const value = (repo ?? '').trim() || DEFAULT_RELEASE_REPO;
  if (!GITHUB_REPO_PATTERN.test(value)) {
    throw new Error(`CLOUDFLARE_RELEASE_REPO must match <owner>/<repo> (got: ${value}).`);
  }
  // GitHub repository paths are case-insensitive, while gh's --signer-workflow
  // SAN regex and DEFAULT_RELEASE_REPO checks are case-sensitive. Canonicalize
  // any casing of the official repo at the boundary so official attestations
  // verify against WindShare/windshare and always pin --source-ref.
  if (value.toLowerCase() === DEFAULT_RELEASE_REPO.toLowerCase()) {
    return DEFAULT_RELEASE_REPO;
  }
  return value;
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
      : `No published release was found in ${repo}. Run Deploy private relay (main source) to deploy from the default branch.`);
  }
  if (!response.ok) {
    throw new Error(`Failed to query GitHub release metadata from ${repo} (HTTP ${response.status}).`);
  }
  const release = await response.json();
  if (release?.draft === true) {
    throw new Error(`Release ${release.tag_name ?? requestedVersion ?? 'latest'} in ${repo} is a draft and cannot be deployed.`);
  }
  if (!requestedVersion && release?.prerelease === true) {
    throw new Error(`Latest release ${release.tag_name ?? ''} in ${repo} is a prerelease; specify an explicit version or run Deploy private relay (main source).`);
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
  const attestationName = releaseAttestationAssetName(version);
  const checksumsAsset = assets.find(asset => asset?.name === CHECKSUMS_ASSET_NAME);
  const archiveAsset = assets.find(asset => asset?.name === archiveName);
  const attestationAsset = assets.find(asset => asset?.name === attestationName);
  const missing = [];
  if (!archiveAsset) missing.push(archiveName);
  if (!checksumsAsset) missing.push(CHECKSUMS_ASSET_NAME);
  if (!attestationAsset) missing.push(attestationName);
  if (missing.length > 0) {
    throw new Error(
      `Release ${version} in ${repo} does not include required asset(s): ${missing.join(', ')}. ` +
      'Run Deploy private relay (main source) until a release with the Cloudflare bundle and provenance attestation is published.',
    );
  }
  return {
    version,
    archiveName,
    attestationName,
    archiveAsset: { name: archiveAsset.name, url: archiveAsset.url, browserDownloadUrl: archiveAsset.browser_download_url },
    checksumsAsset: { name: checksumsAsset.name, url: checksumsAsset.url, browserDownloadUrl: checksumsAsset.browser_download_url },
    attestationAsset: { name: attestationAsset.name, url: attestationAsset.url, browserDownloadUrl: attestationAsset.browser_download_url },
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

export function parseReleaseAttestationBundle(rawBytes, assetName = 'release attestation') {
  let text;
  let parsed;
  try {
    text = new TextDecoder('utf-8', { fatal: true }).decode(rawBytes);
    parsed = JSON.parse(text);
  } catch {
    throw new Error(`Invalid Sigstore attestation bundle JSON in ${assetName}.`);
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new Error(`Invalid Sigstore attestation bundle JSON in ${assetName}.`);
  }
  return text;
}

export async function downloadReleaseAsset(asset, { token = '', maxBytes, fetchImpl = fetch }) {
  // Prefer the authenticated GitHub API asset endpoint when a token is available
  // (uses authenticated rate limits and supports same-repo GitHub Enterprise Cloud
  // private releases), and always drop Authorization before following redirects to CDN.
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

export function attestationCommandEnv(baseEnv = process.env) {
  // Local bundle verification checks signatures against Sigstore and GitHub
  // public TUF trusted roots without querying api.github.com or needing
  // Cloudflare secrets or GitHub API tokens.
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

export async function fetchAndExtractReleaseBundle({
  releaseRepo = DEFAULT_RELEASE_REPO,
  requestedVersion = null,
  outDir,
  token = '',
  fetchImpl = fetch,
  spawnImpl = spawnSync,
  verifyAttestation = verifyReleaseAttestation,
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
  const attestationBytes = await downloadReleaseAsset(release.attestationAsset, {
    token,
    maxBytes: MAX_ATTESTATIONS_BYTES,
    fetchImpl,
  });
  const attestationJson = parseReleaseAttestationBundle(attestationBytes, release.attestationName);

  await mkdir(outDir, { recursive: true });
  const archivePath = join(outDir, release.archiveName);
  const attestationPath = join(outDir, release.attestationName);
  await writeFile(archivePath, archiveBytes);
  await writeFile(attestationPath, attestationJson, 'utf8');
  try {
    const attestation = await verifyAttestation({
      archivePath,
      bundlePath: attestationPath,
      releaseRepo: repo,
      spawnImpl,
    });
    const { bundleDir, manifest, lockSha256 } = await extractVerifiedBundle({
      archivePath,
      expectedVersion: release.version,
      destinationDir: outDir,
    });
    return {
      bundleDir,
      version: manifest.version,
      versionSelection: normalizedVersion === null ? 'latest' : 'tag',
      revision: manifest.revision,
      sha256: actualSha256,
      lockSha256,
      attestationAsset: release.attestationName,
      signerWorkflow: attestation.signerWorkflow,
    };
  } finally {
    await rm(archivePath, { force: true });
    await rm(attestationPath, { force: true });
  }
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
  const operationId = process.env.GITHUB_RUN_ID ?? 'local';
  const token = process.env.GH_TOKEN || process.env.GITHUB_TOKEN || '';

  try {
    if (command !== 'fetch') {
      throw new Error('Usage: fetch.mjs fetch [--repo <owner/repo>] [--version <vX.Y.Z>] [--out <dir>]');
    }
    const { values: flags } = parseArgs({
      args: rest,
      options: {
        repo: { type: 'string' },
        version: { type: 'string' },
        out: { type: 'string' },
      },
      strict: true,
      allowPositionals: false,
    });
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
      bundle_sha256: fetched.sha256,
      version: fetched.version,
      version_selection: fetched.versionSelection,
      revision: fetched.revision,
      lock_sha256: fetched.lockSha256,
    });
    console.log(JSON.stringify({
      event: 'cloudflare_release_bundle_ready',
      operationId,
      version: fetched.version,
      versionSelection: fetched.versionSelection,
      revision: fetched.revision,
      sha256: fetched.sha256,
      lockSha256: fetched.lockSha256,
      attestationAsset: fetched.attestationAsset,
      signerWorkflow: fetched.signerWorkflow,
    }));
  } catch (error) {
    console.error(JSON.stringify({
      event: 'release_bundle_fetch_failed',
      operationId,
      message: error.message,
    }));
    process.exitCode = 1;
  }
}
