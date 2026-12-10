import { serveDirectory } from './directory-mirror.mjs';

const RELEASES = 'https://github.com/WindShare/windshare/releases';
// Published archives carry exact release tags; immutable versioned routes match CN static hosting 1:1.
const RELEASE_VERSION = /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/;
const ASSET_NAME = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$/;
const SAFE_INSTALL_ORIGIN = /^https?:\/\/[A-Za-z0-9.:-]+$/;
const DEFAULT_DOWNLOAD_BASE_LINE = /^DEFAULT_DOWNLOAD_BASE="[^"\r\n]*"$/m;

async function fetchStaticAsset(request, env, url, assetMethod = request.method) {
  if (request.method !== 'GET' && request.method !== 'HEAD') {
    return { response: new Response(null, { status: 405, headers: { Allow: 'GET, HEAD' } }) };
  }
  // Strip client conditional/Range headers so ASSETS cannot return 304
  // (misclassified as 404) or 206 partial slices to text rewriters.
  const asset = await env.ASSETS.fetch(new Request(new URL(url.pathname, url.origin), { method: assetMethod }));
  if (asset.status === 404) {
    await asset.body?.cancel();
    return { response: new Response(null, { status: 404 }) };
  }
  if (asset.status !== 200) {
    await asset.body?.cancel();
    console.warn('frontend_asset_fetch_failed', { path: url.pathname, status: asset.status });
    return { response: new Response(null, { status: 503, headers: { 'Cache-Control': 'no-store' } }) };
  }
  const contentType = asset.headers.get('Content-Type') ?? '';
  // Reject SPA HTML fallback so missing installer or manifest endpoints never return HTML.
  if (contentType.toLowerCase().includes('text/html')) {
    await asset.body?.cancel();
    return { response: new Response(null, { status: 404 }) };
  }
  return { asset };
}

function staticAssetHeaders(contentType, cacheControl) {
  return {
    'Content-Type': contentType,
    'Cache-Control': cacheControl,
    'X-Content-Type-Options': 'nosniff',
  };
}

async function serveStaticAsset(request, env, url, contentType, cacheControl) {
  const { asset, response } = await fetchStaticAsset(request, env, url);
  if (response) return response;
  if (request.method === 'HEAD') {
    await asset.body?.cancel();
    return new Response(null, {
      status: 200,
      headers: staticAssetHeaders(contentType, cacheControl),
    });
  }
  return new Response(asset.body, {
    status: 200,
    headers: staticAssetHeaders(contentType, cacheControl),
  });
}

async function serveHostedInstaller(request, env, url) {
  // Always read the bundled script via GET so HEAD also validates origin/template integrity.
  const { asset, response } = await fetchStaticAsset(request, env, url, 'GET');
  if (response) return response;
  const source = await asset.text();
  // Fail loudly instead of serving a script bound to the wrong origin if the
  // bundled installer template ever drifts out of sync with this handler.
  if (!SAFE_INSTALL_ORIGIN.test(url.origin) || !DEFAULT_DOWNLOAD_BASE_LINE.test(source)) {
    console.error('hosted_installer_origin_bind_failed', { origin: url.origin });
    return new Response(null, { status: 500, headers: { 'Cache-Control': 'no-store' } });
  }
  if (request.method === 'HEAD') {
    return new Response(null, { status: 200, headers: staticAssetHeaders('text/plain; charset=utf-8', 'no-cache') });
  }
  const body = source.replace(DEFAULT_DOWNLOAD_BASE_LINE, `DEFAULT_DOWNLOAD_BASE="${url.origin}/downloads"`);
  return new Response(body, { status: 200, headers: staticAssetHeaders('text/plain; charset=utf-8', 'no-cache') });
}

export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    if (url.pathname === '/get-wind.sh') {
      return serveHostedInstaller(request, env, url);
    }
    if (url.pathname === '/downloads/latest') {
      return serveStaticAsset(request, env, url, 'text/plain; charset=utf-8', 'public, max-age=60');
    }
    if (url.pathname === '/downloads/manifest.json') {
      return serveStaticAsset(request, env, url, 'application/json; charset=utf-8', 'public, max-age=60');
    }
    if (url.pathname.startsWith('/downloads/')) {
      if (request.method !== 'GET' && request.method !== 'HEAD') return new Response(null, { status: 405, headers: { Allow: 'GET, HEAD' } });
      const parts = url.pathname.slice('/downloads/'.length).split('/');
      const [version, asset] = parts;
      if (parts.length !== 2 || !RELEASE_VERSION.test(version) || !ASSET_NAME.test(asset) || ['.', '..'].includes(asset)) {
        return new Response(null, { status: 404 });
      }
      return new Response(null, {
        status: 302,
        headers: { Location: `${RELEASES}/download/${version}/${asset}`, 'Cache-Control': 'public, max-age=300' },
      });
    }
    if (url.pathname === '/.well-known/windshare-network') return serveDirectory(request, env);
    return env.ASSETS.fetch(request);
  },
};
