import { compare, directoryRevision, exceedsWireLimit } from './directory-revision.mjs';

const mirrors = new WeakMap();
const EDGE_TTL = 60;
const SAMPLE_RATE = 0.01;
const DIRECTORY_KEY = 'windshare-network';
const PUBLIC = { 'Access-Control-Allow-Origin': '*', 'X-Content-Type-Options': 'nosniff', 'Referrer-Policy': 'no-referrer' };

const usable = (revision, now) => Boolean(revision && revision.start <= now && now < revision.until);

function atLeast(candidate, floor) {
  if (!floor) return true;
  if (floor.network && candidate.network !== floor.network) return false;
  const order = compare(candidate, floor);
  return order > 0 || order === 0 && candidate.digest === floor.digest;
}

function sameRevision(a, b) {
  return compare(a, b) === 0
    && a.digest === b.digest
    && (!b.network || a.network === b.network);
}

function recordRead(response, kvGet, selectedFrom) {
  if (Math.random() < SAMPLE_RATE) {
    const fields = { kv_get: kvGet, status: response.status, sample_rate: SAMPLE_RATE };
    if (selectedFrom) fields.selected_from = selectedFrom;
    console.info('directory_read', fields);
  }
  return response;
}

function unavailable() {
  return new Response(null, { status: 503, headers: { ...PUBLIC, 'Cache-Control': 'no-store', 'Retry-After': '30' } });
}

async function asset(request, env) {
  const response = await env.ASSETS.fetch(new Request(request.url, { method: 'GET' }));
  if (response.status === 404) {
    await response.body?.cancel();
    return null;
  }
  if (!response.ok) {
    await response.body?.cancel();
    console.warn('directory_asset_fetch_failed', { status: response.status });
    throw new Error(`Bundled directory asset returned HTTP ${response.status}`);
  }
  // SPA fallback serves index.html with 200 when no directory asset was bundled.
  if (response.headers.get('Content-Type')?.toLowerCase().includes('text/html')) {
    await response.body?.cancel();
    return null;
  }
  return response.text();
}

async function readKv(env) {
  if (!env.DIRECTORY) return { kvGet: 'skipped', raw: null };
  try {
    const raw = await env.DIRECTORY.get(DIRECTORY_KEY, { cacheTtl: EDGE_TTL });
    return { kvGet: raw == null ? 'missing' : 'found', raw };
  } catch (error) {
    console.warn('directory_kv_read_failed', { error: String(error) });
    return { kvGet: 'error', raw: null };
  }
}

async function evaluateKv(previous, raw) {
  if (typeof raw !== 'string' || !raw) return null;
  // KV can keep returning the same revision for its entire edge TTL.
  if (previous?.raw === raw) return previous;
  // Never retain oversized KV blobs in the isolate-scoped cache.
  if (exceedsWireLimit(raw)) {
    if (previous?.oversized !== raw.length) {
      console.warn('directory_kv_rejected', { reason: 'wire_limit', length: raw.length });
    }
    return { oversized: raw.length };
  }
  let copy = null;
  try {
    copy = { body: raw, revision: await directoryRevision(raw) };
  } catch (error) {
    console.warn('directory_kv_rejected', { reason: 'invalid_revision', error: String(error) });
  }
  return { raw, copy };
}

async function bundled(env, request, state) {
  if (state.bundle !== undefined) return state.bundle;
  const body = await asset(request, env);
  // Memoize only definitive deployment facts (present or 404/SPA-absent); transient errors throw above.
  const copy = body === null ? null : { revision: await directoryRevision(body), body };
  state.bundle = copy;
  return copy;
}

async function bundledRevision(env, request, state) {
  // Production Workers know their immutable asset revision without reading the body.
  if (env.BUNDLED_DIRECTORY_REVISION !== undefined) return JSON.parse(env.BUNDLED_DIRECTORY_REVISION);
  return (await bundled(env, request, state))?.revision ?? null;
}

// Serve a stateless 60 s read-through mirror: clients independently verify signatures and
// enforce rollback protection, so the edge mirror avoids long-lived sticky state that
// cannot self-heal after a bad KV write.
export async function serveDirectory(request, env) {
  if (!['GET', 'HEAD'].includes(request.method)) {
    return new Response(null, { status: 405, headers: { ...PUBLIC, Allow: 'GET, HEAD', 'Cache-Control': 'no-store' } });
  }
  let state = mirrors.get(env);
  if (!state) {
    // Store only resolved plain data across requests; never share pending I/O promises across IoContexts.
    state = { bundle: undefined, kv: null };
    mirrors.set(env, state);
  }
  const [{ raw, kvGet }, bundle] = await Promise.all([
    readKv(env),
    bundledRevision(env, request, state).catch(() => null),
  ]);
  // Cache the evaluation only. Each response uses its own read even if an
  // overlapping request finished with different bytes.
  const evaluated = await evaluateKv(state.kv, raw);
  state.kv = evaluated;
  const remote = evaluated?.copy;
  const now = Date.now();
  const floor = bundle && bundle.start <= now ? bundle : null;
  const useRemote = Boolean(remote && usable(remote.revision, now) && atLeast(remote.revision, floor));
  const revision = useRemote ? remote.revision : usable(bundle, now) ? bundle : null;
  if (!revision) return recordRead(unavailable(), kvGet);
  let body = null;
  if (request.method === 'GET') {
    if (useRemote) body = remote.body;
    else {
      const copy = await bundled(env, request, state).catch(() => null);
      if (!copy || !sameRevision(copy.revision, revision)) return recordRead(unavailable(), kvGet);
      body = copy.body;
    }
  }
  const ttl = Math.max(0, Math.min(EDGE_TTL, Math.floor((revision.until - Date.now()) / 1000)));
  const response = new Response(body, { headers: { ...PUBLIC, 'Content-Type': 'application/json', 'Cache-Control': 'public, max-age=' + ttl } });
  return recordRead(response, kvGet, useRemote ? 'kv' : 'bundled');
}
