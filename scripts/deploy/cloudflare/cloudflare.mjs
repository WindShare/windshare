const API_BASE = 'https://api.cloudflare.com/client/v4';
const REQUEST_TIMEOUT_MS = 30_000;
const WORKER_NOT_FOUND = 10007;
const ALL_TRAFFIC = 100;

function singleVersionId(deployment) {
  const versions = deployment?.versions;
  if (!Array.isArray(versions) || versions.length !== 1) return;
  const version = versions[0];
  if (version?.percentage === ALL_TRAFFIC && typeof version.version_id === 'string' && version.version_id.trim()) {
    return version.version_id;
  }
}

async function releaseIdentity(deployments, getVersion, isManagedChange) {
  // A past split or rollback breaks the evidence for a secret-only change.
  // It says nothing about whether traffic is still split today.
  let newer;
  for (const deployment of deployments) {
    const id = singleVersionId(deployment);
    if (!id) break;
    const version = await getVersion(id);
    if (typeof version !== 'object' || Array.isArray(version)) throw new Error('Invalid Cloudflare Worker version.');
    if (newer) {
      const etag = version.resources?.script?.etag;
      if (!etag || etag !== newer.resources?.script?.etag || version.number + 1 !== newer.number ||
          !isManagedChange(version.resources, newer.resources)) break;
    }
    const message = version.annotations?.['workers/message'];
    if (message != null && typeof message !== 'string') throw new Error('Invalid Cloudflare Worker version message.');
    if (message) return { kind: 'marked', message };
    if (!isManagedChange || version.annotations?.['workers/triggered_by'] !== 'secret') break;
    newer = version;
  }
  return { kind: 'unmarked' };
}

export class CloudflareRequestError extends Error {
  constructor(status, codes) {
    super(codes === undefined
      ? `Cloudflare returned invalid JSON (HTTP ${status}).`
      : `Cloudflare request failed (HTTP ${status}, codes ${codes || 'none'}).`);
    this.status = status;
  }
}

export function cloudflareClient({ accountId, workerName, apiToken, fetchImpl = fetch }) {
  if (!apiToken?.trim()) throw new Error('Set the CLOUDFLARE_API_TOKEN repository secret.');
  const accountPath = `/accounts/${accountId}/workers`;
  const workerPath = `${accountPath}/scripts/${workerName}`;
  async function request(path, { method = 'GET', data, allowMissing = false } = {}) {
    const response = await fetchImpl(API_BASE + path, {
      method,
      ...(data === undefined ? {} : { body: JSON.stringify(data) }),
      headers: { ...(data === undefined ? {} : { 'Content-Type': 'application/json' }), Authorization: `Bearer ${apiToken}` },
      signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
      redirect: 'error',
    });
    let body;
    try { body = await response.json(); } catch {
      throw new CloudflareRequestError(response.status);
    }
    // A permission error, unknown account or transient failure is never proof
    // that the deployment is absent. Only the script-specific absence permits creation.
    if (allowMissing && response.status === 404 && body.success === false &&
        body.errors?.length === 1 && body.errors[0].code === WORKER_NOT_FOUND) return null;
    if (!response.ok || body.success !== true || (body.result == null && method === 'GET')) {
      const codes = (body.errors ?? []).map(error => Number(error.code)).join(',');
      throw new CloudflareRequestError(response.status, codes);
    }
    return body.result;
  }
  const get = (path, allowMissing = false) => request(path, { allowMissing });
  const keys = `/accounts/${accountId}/calls/turn_keys`;
  return {
    turnKeys: () => get(keys),
    createTURNKey: name => request(keys, { method: 'POST', data: { name } }),
    deleteTURNKey: id => request(`${keys}/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    putSecret: (name, text) => request(`${workerPath}/secrets`, { method: 'PUT', data: { name, type: 'secret_text', text } }),
    deleteSecret: name => request(`${workerPath}/secrets/${encodeURIComponent(name)}`, { method: 'DELETE' }),
    subdomain: async () => (await get(`${accountPath}/subdomain`)).subdomain,
    settings: () => get(`${workerPath}/settings`, true),
    async activeDeployment() {
      const { deployments } = await get(`${workerPath}/deployments`);
      const current = Array.isArray(deployments) ? deployments[0] : undefined;
      if (Array.isArray(current?.versions) && current.versions.length > 1) return { kind: 'split-traffic' };
      if (!singleVersionId(current)) {
        throw new Error('Cannot confirm the active Cloudflare deployment for the existing Worker.');
      }
      // Source builds only need the traffic check. Resolve release metadata lazily
      // against this same deployment snapshot when comparing a verified bundle.
      const getVersion = id => get(`${workerPath}/versions/${encodeURIComponent(id)}`);
      return { kind: 'single', releaseIdentity: isManagedChange => releaseIdentity(deployments, getVersion, isManagedChange) };
    },
    route: () => get(`${workerPath}/subdomain`),
    zone: zoneId => get(`/zones/${zoneId}`),
    domains: hostname => get(`${accountPath}/domains?hostname=${encodeURIComponent(hostname)}`),
    customHostnames: (zoneId, hostname) => get(`/zones/${zoneId}/custom_hostnames?hostname=${encodeURIComponent(hostname)}`),
    workerRoutes: zoneId => get(`/zones/${zoneId}/workers/routes`),
  };
}
