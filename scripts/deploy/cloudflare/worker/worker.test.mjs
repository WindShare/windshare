import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { serveDirectory } from './directory-mirror.mjs';
import { directoryRevision, MAX_BYTES } from './directory-revision.mjs';
import worker from './frontend-entry.mjs';

const vectors = JSON.parse(readFileSync(new URL('../../../../testdata/network/directory.json', import.meta.url), 'utf8'));
const signed = name => JSON.stringify(vectors.entries.find(entry => entry.name === name).envelope);

test('frontend serves assets, refuses absent directory and redirects only versioned installer paths', async t => {
  const env = { ASSETS: { fetch: async () => new Response('page', { headers: { 'Content-Type': 'text/html' } }) } };
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/share'), env)).status, 200);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/.well-known/windshare-network'), env)).status, 503);
  const download = await worker.fetch(new Request('https://ws.ourworld.top/downloads/v0.1.3/windshare-cli-v0.1.3-windows-x64.zip'), env);
  assert.equal(download.status, 302);
  assert.equal(download.headers.get('Location'), 'https://github.com/WindShare/windshare/releases/download/v0.1.3/windshare-cli-v0.1.3-windows-x64.zip');
  const checksums = await worker.fetch(new Request('https://ws.ourworld.top/downloads/v0.1.3/SHA256SUMS'), env);
  assert.equal(checksums.status, 302);
  assert.equal(checksums.headers.get('Location'), 'https://github.com/WindShare/windshare/releases/download/v0.1.3/SHA256SUMS');
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/downloads/'), env)).status, 404);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/downloads/latest/windshare-cli-v0.1.3-windows-x64.zip'), env)).status, 404);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/downloads/v0.1.3/https:%2F%2Fevil'), env)).status, 404);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/downloads/v0.1.3/windshare-cli-v0.1.3-windows-x64.zip', { method: 'POST' }), env)).status, 405);
  // Missing /get-wind.sh, /downloads/latest, or /downloads/manifest.json must not fall back to SPA HTML.
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/get-wind.sh'), env)).status, 404);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/downloads/latest'), env)).status, 404);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/downloads/manifest.json'), env)).status, 404);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/get-wind.sh', { method: 'POST' }), env)).status, 405);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/downloads/latest', { method: 'POST' }), env)).status, 405);
  assert.equal((await worker.fetch(new Request('https://ws.ourworld.top/downloads/manifest.json', { method: 'POST' }), env)).status, 405);

  const hostedEnv = {
    ASSETS: {
      fetch: async request => {
        // Simulate real Cloudflare Static Assets honoring conditional/Range headers if leaked.
        if (request.headers.has('If-None-Match') || request.headers.has('If-Modified-Since')) {
          return new Response(null, { status: 304 });
        }
        if (request.headers.has('Range')) {
          return new Response('#!/usr/bin/env sh\n', { status: 206, headers: { 'Content-Type': 'application/x-sh' } });
        }
        const { pathname } = new URL(request.url);
        if (pathname === '/get-wind.sh') {
          return new Response('#!/usr/bin/env sh\nDEFAULT_DOWNLOAD_BASE="https://ws.ourworld.top/downloads"\n', {
            headers: { 'Content-Type': 'application/x-sh' },
          });
        }
        if (pathname === '/downloads/latest') return new Response('v0.1.8\n', { headers: { 'Content-Type': 'application/octet-stream' } });
        if (pathname === '/downloads/manifest.json') {
          return new Response('{"version":"v0.1.8","files":["windshare-cli-v0.1.8-windows-x64.zip"]}\n', {
            headers: { 'Content-Type': 'application/json' },
          });
        }
        return new Response('page', { headers: { 'Content-Type': 'text/html' } });
      },
    },
  };
  const installer = await worker.fetch(new Request('https://ws.ourworld.top/get-wind.sh'), hostedEnv);
  assert.equal(installer.status, 200);
  assert.equal(installer.headers.get('Cache-Control'), 'no-cache');
  assert.equal(installer.headers.get('Content-Type'), 'text/plain; charset=utf-8');
  assert.equal(installer.headers.get('X-Content-Type-Options'), 'nosniff');
  assert.equal(await installer.text(), '#!/usr/bin/env sh\nDEFAULT_DOWNLOAD_BASE="https://ws.ourworld.top/downloads"\n');

  // Conditional cache revalidation and Range headers must not trigger 304->404 or 206->500/truncation.
  const revalidatedInstaller = await worker.fetch(new Request('https://windshare.cc/get-wind.sh', {
    headers: { 'If-None-Match': '"abc"', Range: 'bytes=0-15' },
  }), hostedEnv);
  assert.equal(revalidatedInstaller.status, 200);
  assert.equal(await revalidatedInstaller.text(), '#!/usr/bin/env sh\nDEFAULT_DOWNLOAD_BASE="https://windshare.cc/downloads"\n');

  const revalidatedLatest = await worker.fetch(new Request('https://ws.ourworld.top/downloads/latest', {
    headers: { 'If-Modified-Since': 'Wed, 21 Oct 2026 07:28:00 GMT', Range: 'bytes=0-2' },
  }), hostedEnv);
  assert.equal(revalidatedLatest.status, 200);
  assert.equal(await revalidatedLatest.text(), 'v0.1.8\n');

  // Backup and custom frontend hosts keep installer downloads on their own origin.
  const backupInstaller = await worker.fetch(new Request('https://windshare.cc/get-wind.sh'), hostedEnv);
  assert.equal(backupInstaller.status, 200);
  assert.equal(await backupInstaller.text(), '#!/usr/bin/env sh\nDEFAULT_DOWNLOAD_BASE="https://windshare.cc/downloads"\n');

  const headInstaller = await worker.fetch(new Request('https://windshare.cc/get-wind.sh', { method: 'HEAD' }), hostedEnv);
  assert.equal(headInstaller.status, 200);
  assert.equal(await headInstaller.text(), '');

  const latest = await worker.fetch(new Request('https://ws.ourworld.top/downloads/latest'), hostedEnv);
  assert.equal(latest.status, 200);
  assert.equal(latest.headers.get('Cache-Control'), 'public, max-age=60');
  assert.equal(await latest.text(), 'v0.1.8\n');

  const headLatest = await worker.fetch(new Request('https://ws.ourworld.top/downloads/latest', { method: 'HEAD' }), hostedEnv);
  assert.equal(headLatest.status, 200);
  assert.equal(await headLatest.text(), '');

  const manifestRes = await worker.fetch(new Request('https://ws.ourworld.top/downloads/manifest.json', {
    headers: { 'If-None-Match': '"abc"', Range: 'bytes=0-10' },
  }), hostedEnv);
  assert.equal(manifestRes.status, 200);
  assert.equal(manifestRes.headers.get('Content-Type'), 'application/json; charset=utf-8');
  assert.equal(manifestRes.headers.get('Cache-Control'), 'public, max-age=60');
  assert.equal(manifestRes.headers.get('X-Content-Type-Options'), 'nosniff');
  assert.deepEqual(await manifestRes.json(), { version: 'v0.1.8', files: ['windshare-cli-v0.1.8-windows-x64.zip'] });

  const headManifest = await worker.fetch(new Request('https://ws.ourworld.top/downloads/manifest.json', { method: 'HEAD' }), hostedEnv);
  assert.equal(headManifest.status, 200);
  assert.equal(await headManifest.text(), '');

  // Fail loudly if the bundled installer script is missing its origin placeholder (both GET and HEAD).
  const errors = [];
  t.mock.method(console, 'error', (event, fields) => errors.push({ event, ...fields }));
  const driftedEnv = {
    ASSETS: {
      fetch: async () => new Response('#!/usr/bin/env sh\necho drifted\n', {
        headers: { 'Content-Type': 'application/x-sh' },
      }),
    },
  };
  const drifted = await worker.fetch(new Request('https://windshare.cc/get-wind.sh'), driftedEnv);
  assert.equal(drifted.status, 500);
  assert.equal(drifted.headers.get('Cache-Control'), 'no-store');
  const driftedHead = await worker.fetch(new Request('https://windshare.cc/get-wind.sh', { method: 'HEAD' }), driftedEnv);
  assert.equal(driftedHead.status, 500);
  assert.equal(driftedHead.headers.get('Cache-Control'), 'no-store');
  assert.deepEqual(errors, [
    { event: 'hosted_installer_origin_bind_failed', origin: 'https://windshare.cc' },
    { event: 'hosted_installer_origin_bind_failed', origin: 'https://windshare.cc' },
  ]);
});

test('signed directory mirrors are readable from self-hosted frontends', async t => {
  t.mock.method(Date, 'now', () => Date.parse(vectors.now));
  const bytes = signed('valid');
  const response = await worker.fetch(new Request('https://windshare.cc/.well-known/windshare-network', {
    headers: { Origin: 'https://self-hosted.example' },
  }), { ASSETS: { fetch: async () => new Response(bytes) } });
  assert.equal(response.headers.get('Access-Control-Allow-Origin'), '*');
  assert.equal(response.headers.get('Content-Type'), 'application/json');
  assert.equal(await response.text(), bytes);
});

test('published mirror serves newer KV revisions with a 60s TTL and falls back cleanly on outage', async t => {
  let now = Date.parse(vectors.now);
  t.mock.method(Date, 'now', () => now);
  const warnings = [];
  t.mock.method(console, 'warn', (event, fields) => warnings.push({ event, ...fields }));
  const baseline = signed('valid'), newer = signed('new_generation');
  let current = signed('older_serial'), kvError = null, reads = 0, kvReads = 0;
  const env = {
    BUNDLED_DIRECTORY_REVISION: JSON.stringify(await directoryRevision(baseline)),
    DIRECTORY: {
      async get(key, options) {
        kvReads++;
        assert.equal(key, 'windshare-network');
        assert.deepEqual(options, { cacheTtl: 60 });
        if (kvError) throw kvError;
        return current;
      },
    },
    ASSETS: { fetch: async () => { reads++; return new Response(baseline); } },
  };
  const request = new Request('https://windshare.cc/.well-known/windshare-network');
  const serve = (req = request, bindings = env) => serveDirectory(req, bindings);

  assert.equal(await (await serve()).text(), baseline);
  current = newer;
  const live = await serve();
  assert.equal(await live.text(), newer);
  assert.equal(live.headers.get('cache-control'), 'public, max-age=60');
  assert.equal(await (await serve(new Request(request, { method: 'HEAD' }))).text(), '');
  assert.equal(reads, 1);
  assert.equal(kvReads, 3, 'HEAD reads the current revision from KV');

  // Clearing KV or encountering a KV outage falls back to the valid bundled snapshot without sticky state.
  current = null;
  assert.equal(await (await serve()).text(), baseline);
  kvError = new Error('kv outage');
  assert.equal(await (await serve()).text(), baseline);
  kvError = null;
  assert.equal(warnings.filter(w => w.event === 'directory_kv_read_failed').length, 1);

  // Once both KV and bundled revisions expire, the mirror returns an uncached 503.
  current = newer;
  now = (await directoryRevision(newer)).until + 1;
  const unavailable = await serve();
  assert.equal(unavailable.status, 503);
  assert.equal(unavailable.headers.get('cache-control'), 'no-store');
  assert.equal(unavailable.headers.get('retry-after'), '30');
});

test('sampled directory reads report KV outcome separately from the final response', async t => {
  t.mock.method(Date, 'now', () => Date.parse(vectors.now));
  t.mock.method(Math, 'random', () => 0);
  const events = [];
  t.mock.method(console, 'info', (event, fields) => events.push({ event, ...fields }));
  t.mock.method(console, 'warn', () => {});
  const baseline = signed('valid');
  const bundledRevision = JSON.stringify(await directoryRevision(baseline));
  const request = new Request('https://windshare.cc/.well-known/windshare-network');
  const serve = (get, asset = baseline, method = 'GET') => serveDirectory(new Request(request, { method }), {
    BUNDLED_DIRECTORY_REVISION: bundledRevision,
    DIRECTORY: get && { get },
    ASSETS: { fetch: async () => new Response(asset) },
  });

  await serve(async () => signed('new_generation'));
  await serve(async () => signed('older_serial'));
  await serve(async () => { throw new Error('KV unavailable'); });
  await serve(undefined);
  await serve(async () => null, baseline, 'HEAD');
  // The deployed revision can be known before the actual GET reveals a mismatched asset.
  const unavailable = await serve(async () => null, signed('older_serial'));
  assert.equal(unavailable.status, 503);
  assert.deepEqual(events, [
    { kv_get: 'found', selected_from: 'kv', status: 200 },
    { kv_get: 'found', selected_from: 'bundled', status: 200 },
    { kv_get: 'error', selected_from: 'bundled', status: 200 },
    { kv_get: 'skipped', selected_from: 'bundled', status: 200 },
    { kv_get: 'missing', selected_from: 'bundled', status: 200 },
    { kv_get: 'missing', status: 503 },
  ].map(fields => ({ event: 'directory_read', sample_rate: 0.01, ...fields })));
});

test('mirror recovers from a bad high-revision KV write at the next read', async t => {
  let now = Date.parse(vectors.now);
  t.mock.method(Date, 'now', () => now);
  const baseline = signed('valid'), newer = signed('new_generation'), expiredHigh = signed('expired_generation');
  const encodeJson = value => Buffer.from(JSON.stringify(value)).toString('base64url');
  const forgedHigh = JSON.stringify({
    payload: encodeJson({
      format: 1, network: 'test', generation: 999, serial: 1,
      issued_at: '2026-11-12T23:00:00Z', expires_at: '2026-11-14T00:00:00Z',
    }),
    certificate: {
      root: 'primary',
      payload: encodeJson({
        format: 1, network: 'test', generation: 999, key: 'forged',
        not_before: '2026-11-12T00:00:00Z', expires_at: '2026-12-13T00:00:00Z',
      }),
      signature: 'bad',
    },
    signature: 'bad',
  });
  let current = forgedHigh;
  const env = {
    BUNDLED_DIRECTORY_REVISION: JSON.stringify(await directoryRevision(baseline)),
    DIRECTORY: { get: async () => current },
    ASSETS: { fetch: async () => new Response(baseline) },
  };
  const request = new Request('https://windshare.cc/.well-known/windshare-network');

  // Even if an unverified high revision enters KV, responses stay short-cached and never latch monotonically.
  const poisoned = await serveDirectory(request, env);
  assert.equal(await poisoned.text(), forgedHigh);
  assert.equal(poisoned.headers.get('cache-control'), 'public, max-age=60');

  // A repaired lower generation becomes eligible at the next KV read.
  current = newer;
  assert.equal(await (await serveDirectory(request, env)).text(), newer);
  current = null;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);

  // An expired high-revision KV copy never locks out a still-usable bundled snapshot.
  now = (await directoryRevision(expiredHigh)).until + 1;
  current = expiredHigh;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
});

test('directoryRevision enforces structural bounds and rejects mismatched KV networks', async t => {
  t.mock.method(Date, 'now', () => Date.parse(vectors.now));
  const warnings = [];
  t.mock.method(console, 'warn', (event, fields) => warnings.push({ event, ...fields }));
  const encodeJson = value => Buffer.from(JSON.stringify(value)).toString('base64url');
  const envelope = (payload, grant) => JSON.stringify({
    payload: encodeJson(payload),
    certificate: { root: 'primary', payload: encodeJson(grant), signature: 'sig' },
    signature: 'sig',
  });
  const baseGrant = {
    format: 1, network: 'test', generation: 1, key: 'key',
    not_before: '2026-11-12T00:00:00Z', expires_at: '2026-12-13T00:00:00Z',
  };
  const basePayload = {
    format: 1, network: 'test', generation: 1, serial: 42,
    issued_at: '2026-11-12T23:00:00Z', expires_at: '2026-11-14T00:00:00Z',
  };

  // Production release export parses cleanly.
  const production = readFileSync(new URL('../../../../deploy/network/windshare-network.json', import.meta.url), 'utf8');
  const prodRev = await directoryRevision(production);
  assert.equal(prodRev.network, 'windshare');

  // Generation forgery, excessive lifetimes, pre-grant issuance, and non-string timestamps are rejected.
  await assert.rejects(directoryRevision(signed('generation_forgery')), /Invalid directory revision/);
  await assert.rejects(directoryRevision(envelope({ ...basePayload, expires_at: '2027-03-01T00:00:00Z' }, baseGrant)), /Invalid directory revision/);
  await assert.rejects(directoryRevision(envelope(basePayload, { ...baseGrant, expires_at: '2027-06-01T00:00:00Z' })), /Invalid directory revision/);
  await assert.rejects(directoryRevision(envelope({ ...basePayload, issued_at: '2026-11-11T00:00:00Z' }, baseGrant)), /Invalid directory revision/);
  await assert.rejects(directoryRevision(envelope({ ...basePayload, expires_at: 2099 }, baseGrant)), /Invalid directory revision/);
  await assert.rejects(directoryRevision(envelope({ ...basePayload, format: 2 }, baseGrant)), /Invalid directory revision/);

  // A KV envelope for another network cannot displace the bundled network snapshot.
  const baseline = signed('valid');
  const wrongNetwork = envelope(
    { ...basePayload, network: 'staging', generation: 99, serial: 1 },
    { ...baseGrant, network: 'staging', generation: 99 },
  );
  const env = {
    BUNDLED_DIRECTORY_REVISION: JSON.stringify(await directoryRevision(baseline)),
    DIRECTORY: { get: async () => wrongNetwork },
    ASSETS: { fetch: async () => new Response(baseline) },
  };
  const request = new Request('https://windshare.cc/.well-known/windshare-network');
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.deepEqual(warnings, []);
});

test('ordinary requests see changes at the next KV read and reuse identical evaluations', async t => {
  t.mock.method(Date, 'now', () => Date.parse(vectors.now));
  const baseline = signed('valid'), newer = signed('new_generation');
  let current = baseline;
  const env = {
    BUNDLED_DIRECTORY_REVISION: JSON.stringify(await directoryRevision(baseline)),
    DIRECTORY: { get: async () => current },
  };
  const request = new Request('https://windshare.cc/.well-known/windshare-network');
  const read = async () => (await serveDirectory(request, env)).text();
  const digest = t.mock.method(crypto.subtle, 'digest');
  assert.equal(await read(), baseline);
  current = newer;
  assert.equal(await read(), newer);
  const count = digest.mock.callCount();
  assert.equal(count, 2);
  assert.equal(await read(), newer);
  assert.equal(digest.mock.callCount(), count);
});

test('concurrent directory reads never pin an older revision in either completion order', async t => {
  t.mock.method(Date, 'now', () => Date.parse(vectors.now));
  const baseline = signed('valid'), newer = signed('new_generation');
  const request = new Request('https://windshare.cc/.well-known/windshare-network');
  for (const oldFirst of [true, false]) {
    const oldRead = Promise.withResolvers(), newRead = Promise.withResolvers();
    let reads = 0;
    const env = {
      BUNDLED_DIRECTORY_REVISION: JSON.stringify(await directoryRevision(baseline)),
      DIRECTORY: { get: async () => [oldRead.promise, newRead.promise, newer][reads++] },
    };
    const oldResponse = serveDirectory(request, env);
    const newResponse = serveDirectory(request, env);
    if (oldFirst) {
      oldRead.resolve(baseline);
      assert.equal(await (await oldResponse).text(), baseline);
    }
    newRead.resolve(newer);
    assert.equal(await (await newResponse).text(), newer);
    if (!oldFirst) {
      oldRead.resolve(baseline);
      assert.equal(await (await oldResponse).text(), baseline);
    }
    assert.equal(await (await serveDirectory(request, env)).text(), newer);
    assert.equal(reads, 3);
  }
});

test('mirror isolates stalled ASSETS fetches across requests', async t => {
  t.mock.method(Date, 'now', () => Date.parse(vectors.now));
  const baseline = signed('valid');
  const request = new Request('https://windshare.cc/.well-known/windshare-network');

  // A stalled/canceled request on cold start must not poison subsequent requests' bundle fetch.
  let assetCalls = 0;
  const env = {
    DIRECTORY: { get: async () => null },
    ASSETS: { fetch: () => (++assetCalls === 1 ? new Promise(() => {}) : Promise.resolve(new Response(baseline))) },
  };
  const req1 = serveDirectory(request, env);
  const req2 = await serveDirectory(request, env);
  assert.equal(req2.status, 200);
  assert.equal(await req2.text(), baseline);
  // Request 3 hits cached plain data without re-running ASSETS.fetch.
  const req3 = await serveDirectory(request, env);
  assert.equal(req3.status, 200);
  assert.equal(await req3.text(), baseline);
  assert.equal(assetCalls, 2);
  void req1;
});

test('transient ASSETS 5xx does not poison bundled directory cache while 404 and SPA HTML stay memoized', async t => {
  t.mock.method(Date, 'now', () => Date.parse(vectors.now));
  const warnings = [];
  t.mock.method(console, 'warn', (event, fields) => warnings.push({ event, ...fields }));
  const baseline = signed('valid'), older = signed('older_serial');
  const request = new Request('https://windshare.cc/.well-known/windshare-network');

  // 1. Production mode (BUNDLED_DIRECTORY_REVISION set): transient 5xx (including HTML error pages) retries until 200.
  let prodAssetCalls = 0;
  const prodResponses = [
    () => new Response('<html>503</html>', { status: 503, headers: { 'Content-Type': 'text/html; charset=utf-8' } }),
    () => new Response(null, { status: 500 }),
    () => new Response(baseline),
  ];
  const prodEnv = {
    BUNDLED_DIRECTORY_REVISION: JSON.stringify(await directoryRevision(baseline)),
    DIRECTORY: { get: async () => null },
    ASSETS: { fetch: async () => prodResponses[prodAssetCalls++]() },
  };
  assert.equal((await serveDirectory(request, prodEnv)).status, 503);
  assert.equal((await serveDirectory(request, prodEnv)).status, 503);
  const prodRecovered = await serveDirectory(request, prodEnv);
  assert.equal(prodRecovered.status, 200);
  assert.equal(await prodRecovered.text(), baseline);
  const prodCached = await serveDirectory(request, prodEnv);
  assert.equal(prodCached.status, 200);
  assert.equal(await prodCached.text(), baseline);
  assert.equal(prodAssetCalls, 3);

  // 2. Without BUNDLED_DIRECTORY_REVISION: recovery restores bundled floor protection against older KV revisions.
  let devAssetCalls = 0;
  const devEnv = {
    DIRECTORY: { get: async () => older },
    ASSETS: {
      fetch: async () => (++devAssetCalls === 1
        ? new Response('<html>502</html>', { status: 502, headers: { 'Content-Type': 'text/html' } })
        : new Response(baseline)),
    },
  };
  assert.equal(await (await serveDirectory(request, devEnv)).text(), older);
  assert.equal(await (await serveDirectory(request, devEnv)).text(), baseline);
  assert.equal(await (await serveDirectory(request, devEnv)).text(), baseline);
  assert.equal(devAssetCalls, 2);

  // 3. Definitive absence (404 and 200 text/html SPA fallback) remains memoized across requests.
  for (const makeAbsent of [
    () => new Response('not found', { status: 404 }),
    () => new Response('<html>spa</html>', { status: 200, headers: { 'Content-Type': 'text/html' } }),
  ]) {
    let absentCalls = 0;
    const absentEnv = { ASSETS: { fetch: async () => { absentCalls++; return makeAbsent(); } } };
    assert.equal((await serveDirectory(request, absentEnv)).status, 503);
    assert.equal((await serveDirectory(request, absentEnv)).status, 503);
    assert.equal(absentCalls, 1);
  }

  assert.deepEqual(warnings, [
    { event: 'directory_asset_fetch_failed', status: 503 },
    { event: 'directory_asset_fetch_failed', status: 500 },
    { event: 'directory_asset_fetch_failed', status: 502 },
  ]);
});

test('oversized KV payloads are rejected without pinning isolate memory and recovery clears KV cache', async t => {
  t.mock.method(Date, 'now', () => Date.parse(vectors.now));
  const warnings = [];
  t.mock.method(console, 'warn', (event, fields) => warnings.push({ event, ...fields }));
  const baseline = signed('valid'), newer = signed('new_generation');
  const bundledRevision = JSON.stringify(await directoryRevision(baseline));
  const oversizedAscii = 'x'.repeat(MAX_BYTES + 1);
  const oversizedUtf8 = '中'.repeat(Math.floor(MAX_BYTES / 3) + 1);
  const invalidSmall = '{not-json';
  const request = new Request('https://windshare.cc/.well-known/windshare-network');
  let current = null;
  const env = {
    BUNDLED_DIRECTORY_REVISION: bundledRevision,
    DIRECTORY: { get: async () => current },
    ASSETS: { fetch: async () => new Response(baseline) },
  };
  const encodeSpy = t.mock.method(TextEncoder.prototype, 'encode');
  const encodedCount = value => encodeSpy.mock.calls.filter(call => call.arguments[0] === value).length;

  // Strings longer than MAX_BYTES fail fast without allocating an encoded UTF-8 buffer.
  await assert.rejects(directoryRevision(oversizedAscii), /wire limit/);
  assert.equal(encodedCount(oversizedAscii), 0);

  // Repeated oversized ASCII KV values fall back cleanly with zero TextEncoder allocations and one warning.
  current = oversizedAscii;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(encodedCount(oversizedAscii), 0);
  assert.equal(warnings.filter(w => w.event === 'directory_kv_rejected' && w.reason === 'wire_limit').length, 1);

  // Multi-byte UTF-8 payloads that exceed MAX_BYTES are never memoized in state.kv.
  current = oversizedUtf8;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(encodedCount(oversizedUtf8), 2);
  assert.equal(warnings.filter(w => w.event === 'directory_kv_rejected' && w.reason === 'wire_limit').length, 2);

  // Within-limit rejected payloads stay memoized so repeat requests do not re-evaluate them.
  current = invalidSmall;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  const smallFirstCalls = encodedCount(invalidSmall);
  assert.ok(smallFirstCalls > 0);
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(encodedCount(invalidSmall), smallFirstCalls);
  assert.equal(warnings.filter(w => w.event === 'directory_kv_rejected' && w.reason === 'invalid_revision').length, 1);

  // Receiving an oversized KV value clears any prior cached KV entry.
  current = oversizedAscii;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(encodedCount(oversizedAscii), 0);
  current = invalidSmall;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(encodedCount(invalidSmall), smallFirstCalls * 2);

  // Clearing KV (null) or switching to a valid KV copy also clears prior rejected KV cache.
  current = null;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  current = invalidSmall;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(encodedCount(invalidSmall), smallFirstCalls * 3);

  current = newer;
  assert.equal(await (await serveDirectory(request, env)).text(), newer);
  current = invalidSmall;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(encodedCount(invalidSmall), smallFirstCalls * 4);
  current = newer;
  assert.equal(await (await serveDirectory(request, env)).text(), newer);
  current = invalidSmall;
  assert.equal(await (await serveDirectory(request, env)).text(), baseline);
  assert.equal(encodedCount(invalidSmall), smallFirstCalls * 5);
});

test('frontend static asset handler cancels discarded bodies and surfaces ASSETS 5xx as 503', async t => {
  const warnings = [];
  t.mock.method(console, 'warn', (event, fields) => warnings.push({ event, ...fields }));

  function trackedResponse(bodyText, init) {
    let canceled = false;
    const stream = new ReadableStream({
      start(controller) {
        if (bodyText) controller.enqueue(new TextEncoder().encode(bodyText));
        controller.close();
      },
      cancel() {
        canceled = true;
      },
    });
    return { response: new Response(stream, init), isCanceled: () => canceled };
  }

  const cases = [
    { path: '/get-wind.sh', status: 200, headers: { 'Content-Type': 'text/html; charset=utf-8' }, body: '<html>spa</html>', wantStatus: 404 },
    { path: '/downloads/latest', status: 404, headers: { 'Content-Type': 'text/plain' }, body: 'not found', wantStatus: 404 },
    { path: '/get-wind.sh', status: 503, headers: { 'Content-Type': 'text/html; charset=utf-8' }, body: '<html>503</html>', wantStatus: 503 },
    { path: '/downloads/latest', status: 500, headers: { 'Content-Type': 'text/plain' }, body: 'boom', wantStatus: 503 },
    { path: '/downloads/manifest.json', status: 502, headers: { 'Content-Type': 'text/html' }, body: '<html>502</html>', wantStatus: 503 },
  ];

  for (const item of cases) {
    const tracked = trackedResponse(item.body, { status: item.status, headers: item.headers });
    const res = await worker.fetch(new Request(`https://windshare.cc${item.path}`), {
      ASSETS: { fetch: async () => tracked.response },
    });
    assert.equal(res.status, item.wantStatus);
    assert.equal(tracked.isCanceled(), true, `expected body cancel for ${item.path} (${item.status})`);
    if (item.wantStatus === 503) {
      assert.equal(res.headers.get('Cache-Control'), 'no-store');
    }
  }

  assert.deepEqual(warnings, [
    { event: 'frontend_asset_fetch_failed', path: '/get-wind.sh', status: 503 },
    { event: 'frontend_asset_fetch_failed', path: '/downloads/latest', status: 500 },
    { event: 'frontend_asset_fetch_failed', path: '/downloads/manifest.json', status: 502 },
  ]);

  const headTracked = trackedResponse('v0.1.9\n', { status: 200, headers: { 'Content-Type': 'text/plain' } });
  const headRes = await worker.fetch(new Request('https://windshare.cc/downloads/latest', { method: 'HEAD' }), {
    ASSETS: { fetch: async () => headTracked.response },
  });
  assert.equal(headRes.status, 200);
  assert.equal(headTracked.isCanceled(), true);
});
