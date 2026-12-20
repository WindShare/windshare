import { ADMIN_APP_CSS, ADMIN_APP_JS, ADMIN_FAVICON_SVG, ADMIN_HTML } from './admin/assets'
import { handleAdminApi } from './admin/routes'
import { handleCreateCryptoIntent, handleCryptoIntentPreflight } from './checkout/route'
import type { DonationsEnv, RuntimeDeps } from './env'
import { adminSecurityHeaders, getDonationWallStub, jsonResponse } from './http'
import { handleRedeem } from './supershare/redeem'
import {
  handleAfdianWebhook,
  handleKofiWebhook,
  handleNowPaymentsWebhook,
} from './webhooks/handlers'

const PUBLIC_WALL_CACHE_CONTROL = 'public, max-age=15, stale-while-revalidate=60'
const AFDIAN_WEBHOOK_PREFIX = '/v1/donations/webhooks/afdian/'

type WorkerDeps = Partial<RuntimeDeps>

function resolveRuntimeDeps(deps?: WorkerDeps): RuntimeDeps {
  return {
    fetchFn: deps?.fetchFn ?? ((input, init) => fetch(input, init)),
    nowSec: deps?.nowSec ?? (() => Math.floor(Date.now() / 1000)),
  }
}

function handleAdminAssetRoute(method: string, pathname: string): Response | null {
  if (method !== 'GET') return null
  if (pathname === '/admin' || pathname === '/admin/') {
    return new Response(ADMIN_HTML, {
      status: 200,
      headers: adminSecurityHeaders('text/html; charset=utf-8'),
    })
  }
  if (pathname === '/admin/app.js') {
    return new Response(ADMIN_APP_JS, {
      status: 200,
      headers: adminSecurityHeaders('application/javascript; charset=utf-8'),
    })
  }
  if (pathname === '/admin/app.css') {
    return new Response(ADMIN_APP_CSS, {
      status: 200,
      headers: adminSecurityHeaders('text/css; charset=utf-8'),
    })
  }
  if (pathname === '/admin/favicon.svg') {
    return new Response(ADMIN_FAVICON_SVG, {
      status: 200,
      headers: adminSecurityHeaders('image/svg+xml; charset=utf-8'),
    })
  }
  return null
}

async function handlePublicWall(request: Request, env: DonationsEnv): Promise<Response> {
  const result = await getDonationWallStub(env).getPublicWall(request.headers.get('If-None-Match'))
  const headers = new Headers({
    'Access-Control-Allow-Origin': '*',
    'Cache-Control': PUBLIC_WALL_CACHE_CONTROL,
    ETag: result.etag,
    'X-Content-Type-Options': 'nosniff',
  })
  if (result.notModified) {
    return new Response(null, { status: 304, headers })
  }
  headers.set('Content-Type', 'application/json; charset=utf-8')
  return new Response(result.json, { status: 200, headers })
}

async function handleWebhookRoute(
  request: Request,
  env: DonationsEnv,
  pathname: string,
  deps: RuntimeDeps,
): Promise<Response | null> {
  if (request.method !== 'POST') return null
  if (pathname === '/v1/donations/webhooks/kofi') {
    return handleKofiWebhook(request, env, deps)
  }
  if (pathname === '/v1/donations/webhooks/nowpayments') {
    return handleNowPaymentsWebhook(request, env, deps)
  }
  if (pathname.startsWith(AFDIAN_WEBHOOK_PREFIX)) {
    const secretSegment = pathname.slice(AFDIAN_WEBHOOK_PREFIX.length)
    if (secretSegment.length === 0 || secretSegment.includes('/')) {
      return jsonResponse({ error: 'not_found' }, 404, { 'Cache-Control': 'no-store' })
    }
    return handleAfdianWebhook(request, env, secretSegment, deps)
  }
  return null
}

export async function handleWorkerFetch(
  request: Request,
  env: DonationsEnv,
  deps?: WorkerDeps,
): Promise<Response> {
  const url = new URL(request.url)
  const { method } = request
  const { pathname } = url
  const runtime = resolveRuntimeDeps(deps)

  if (method === 'GET' && pathname === '/healthz') {
    return jsonResponse({ ok: true, service: 'windshare-donations' }, 200, {
      'Cache-Control': 'no-store',
    })
  }
  if (method === 'GET' && pathname === '/v1/donations/wall') {
    return handlePublicWall(request, env)
  }
  if (method === 'OPTIONS' && pathname === '/v1/donations/crypto-intents') {
    return handleCryptoIntentPreflight(request, env)
  }
  if (method === 'POST' && pathname === '/v1/donations/crypto-intents') {
    return handleCreateCryptoIntent(request, env, runtime)
  }

  if (method === 'POST' && pathname === '/v1/supershare/redeem') return handleRedeem(request, env, runtime.nowSec)

  const webhookResponse = await handleWebhookRoute(request, env, pathname, runtime)
  if (webhookResponse !== null) return webhookResponse

  const adminAsset = handleAdminAssetRoute(method, pathname)
  if (adminAsset !== null) return adminAsset

  if (pathname.startsWith('/v1/admin/')) {
    return handleAdminApi(request, env, url, runtime)
  }

  return jsonResponse({ error: 'not_found' }, 404, { 'Cache-Control': 'no-store' })
}
