import { once } from 'node:events'
import { access, readFile, stat } from 'node:fs/promises'
import { createServer as createHttpServer, type IncomingMessage, type ServerResponse } from 'node:http'
import { dirname, extname, join, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'

import { build as buildViteApp, createServer as createViteServer, type ViteDevServer } from 'vite'
import { DISCOVERY_PATH, type NativePickupProxy } from './pickup/native-proxy.ts'

const REPOSITORY_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../..')
const WEB_ROOT = join(REPOSITORY_ROOT, 'web')
const PREPARED_FRONTEND_DIRECTORY_NAME = 'web-dist'
const LOOPBACK_HOST = '127.0.0.1'
const INDEX_HTML_FILE = 'index.html'
const IMMUTABLE_ASSET_PREFIX = '/assets/'
const IMMUTABLE_CACHE_CONTROL = 'public, max-age=31536000, immutable'
const REVALIDATE_CACHE_CONTROL = 'no-cache'
const NETWORK_DIRECTORY_PATH = '/.well-known/windshare-network'
const OPTIMIZER_SETTLE_ITERATION_LIMIT = 16

// Pre-declare the app entry and browser-evaluated dev harness entries so Vite's
// cold optimizer bundles every bare package before navigation instead of racing
// dynamic imports with a dropped `full-reload` under `hmr: false`.
const DEV_MODULE_OPTIMIZE_ENTRIES = Object.freeze([
  'index.html',
  'e2e/fixtures/hot-switch-page-runtime.ts',
  'test/ice-topology/rtc-capability.ts',
])

const CONTENT_TYPES: Readonly<Record<string, string>> = Object.freeze({
  '.css': 'text/css; charset=utf-8',
  '.html': 'text/html; charset=utf-8',
  '.ico': 'image/x-icon',
  '.js': 'text/javascript; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.png': 'image/png',
  '.svg': 'image/svg+xml',
  '.txt': 'text/plain; charset=utf-8',
  '.wasm': 'application/wasm',
  '.webmanifest': 'application/manifest+json; charset=utf-8',
  '.woff2': 'font/woff2',
})

const HTTP_STATUS = Object.freeze({
  ok: 200,
  badRequest: 400,
  forbidden: 403,
  notFound: 404,
  methodNotAllowed: 405,
})

export type ProductFrontendMode = 'built-bundle' | 'dev-modules'

export interface ProductFrontend {
  readonly url: string
  close(): Promise<void>
}

export function preparedProductFrontendDirectory(suiteDirectory: string): string {
  return join(suiteDirectory, PREPARED_FRONTEND_DIRECTORY_NAME)
}

export async function buildProductFrontend(outputDirectory: string, releaseFile?: string): Promise<void> {
  await buildViteApp({
    root: WEB_ROOT,
    logLevel: 'error',
    // Match the CLI's build-time overlay without allowing a runtime trust override.
    resolve: { alias: releaseFile ? [{ find: /^(?:\.\.\/)+deploy\/network\/release\.json$/u, replacement: releaseFile }] : [] },
    build: {
      outDir: outputDirectory,
      emptyOutDir: true,
      manifest: releaseFile !== undefined,
    },
  })
}

/**
 * Serves an immutable pre-built frontend bundle over an OS-assigned loopback
 * port. Serving static built assets eliminates per-test cold Vite dependency
 * scanning/bundling and hundreds of in-process unbundled TS transforms that
 * starve Playwright initialization under concurrent CI load.
 */
export async function serveBuiltProductFrontend(
  distDirectory: string, pickup?: NativePickupProxy,
): Promise<ProductFrontend> {
  await access(join(distDirectory, INDEX_HTML_FILE))
  return listenProductFrontend(distDirectory, pickup)
}

// Split deployments must reserve both entry origins before compiling the release.
export async function listenProductFrontend(
  distDirectory: string, pickup?: NativePickupProxy,
): Promise<ProductFrontend> {
  const root = resolve(distDirectory)
  const indexPath = join(root, INDEX_HTML_FILE)

  const server = createHttpServer((request, response) => {
    if (pickup && request.method === 'GET' && request.url === DISCOVERY_PATH) {
      return pickup.serveDiscovery(response)
    }
    void handleBuiltBundleRequest(root, indexPath, request, response)
  })
  if (pickup) server.on('upgrade', pickup.upgrade)
  await new Promise<void>((resolveListen, rejectListen) => {
    server.once('error', rejectListen)
    server.listen(0, LOOPBACK_HOST, () => {
      server.off('error', rejectListen)
      resolveListen()
    })
  })
  const address = server.address()
  if (address === null || typeof address === 'string') {
    server.close()
    throw new Error('Built product frontend did not expose a loopback listener')
  }

  let closePromise: Promise<void> | undefined
  return {
    url: `http://${LOOPBACK_HOST}:${address.port}`,
    close(): Promise<void> {
      if (closePromise === undefined) {
        closePromise = new Promise<void>((resolveClose, rejectClose) => {
          server.close((error) => {
            if (error === undefined) resolveClose()
            else rejectClose(error)
          })
          // Close idle keep-alive sockets so test teardown finishes immediately.
          pickup?.close()
          server.closeAllConnections()
        })
      }
      return closePromise
    },
  }
}

/** Builds and serves a standalone production frontend for suites without globalSetup. */
export async function startProductFrontend(outputDirectory: string): Promise<ProductFrontend> {
  const distDirectory = preparedProductFrontendDirectory(outputDirectory)
  await buildProductFrontend(distDirectory)
  return await serveBuiltProductFrontend(distDirectory)
}

/**
 * Starts a Vite dev server for scenarios that dynamically import TypeScript
 * test harnesses in the browser, waiting for cold dependency optimization to
 * commit before exposing the URL.
 */
export async function startDevModuleFrontend(cacheDirectory: string): Promise<ProductFrontend> {
  const vite = await createViteServer({
    root: WEB_ROOT,
    // Each stack owns its optimizer cache. Another local Vite instance must
    // not reload a receiver after its one-time capability fragment is consumed.
    cacheDir: cacheDirectory,
    logLevel: 'error',
    optimizeDeps: {
      entries: [...DEV_MODULE_OPTIMIZE_ENTRIES],
    },
    server: { host: LOOPBACK_HOST, port: 0, strictPort: true, hmr: false, watch: null },
  })
  try {
    const listener = vite.httpServer
    if (listener === null) throw new Error('Vite did not create its direct browser listener')
    // Bind directly to port 0 so the OS reserves an ephemeral port atomically
    // instead of probing and rebinding through Vite's helper.
    const listening = once(listener, 'listening')
    listener.listen(0, LOOPBACK_HOST)
    await listening
    await settleDepsOptimizer(vite)
    const address = listener.address()
    if (address === null || typeof address === 'string') {
      throw new Error('Vite did not expose its direct browser listener')
    }
    return {
      url: `http://${LOOPBACK_HOST}:${address.port}`,
      close: () => vite.close(),
    }
  } catch (error) {
    await vite.close().catch(() => undefined)
    throw error
  }
}

async function settleDepsOptimizer(vite: ViteDevServer): Promise<void> {
  const optimizer = vite.environments.client.depsOptimizer
  if (optimizer === undefined) return
  if (optimizer.scanProcessing !== undefined) {
    await optimizer.scanProcessing
  }
  for (let iteration = 0; iteration < OPTIMIZER_SETTLE_ITERATION_LIMIT; iteration += 1) {
    const pending = Object.values(optimizer.metadata.discovered)
      .map((entry) => entry.processing)
      .filter((promise): promise is Promise<void> => promise !== undefined)
    if (pending.length === 0) break
    await Promise.all(pending)
  }
  const remaining = Object.keys(optimizer.metadata.discovered)
  if (remaining.length > 0) {
    throw new Error(`Vite dependency optimizer did not settle pending entries: ${remaining.join(', ')}`)
  }
}

async function handleBuiltBundleRequest(
  root: string,
  indexPath: string,
  request: IncomingMessage,
  response: ServerResponse,
): Promise<void> {
  const method = request.method ?? 'GET'
  if (method !== 'GET' && method !== 'HEAD') {
    sendEmptyResponse(response, HTTP_STATUS.methodNotAllowed)
    return
  }
  const pathname = decodeRequestPathname(request.url ?? '/')
  if (pathname === null) {
    sendEmptyResponse(response, HTTP_STATUS.badRequest)
    return
  }
  const candidate = resolveContainedPath(root, pathname)
  if (candidate === null) {
    sendEmptyResponse(response, HTTP_STATUS.forbidden)
    return
  }

  const target = await resolveServedFile(candidate, indexPath, pathname)
  if (target === null) {
    sendEmptyResponse(response, HTTP_STATUS.notFound)
    return
  }

  try {
    const body = await readFile(target.filePath)
    if (response.destroyed || response.writableEnded) return
    response.writeHead(HTTP_STATUS.ok, {
      'Cache-Control': target.cacheControl,
      'Content-Length': body.byteLength,
      'Content-Type': target.contentType,
    })
    if (method === 'HEAD') response.end()
    else response.end(body)
  } catch {
    if (!response.destroyed && !response.headersSent) {
      sendEmptyResponse(response, HTTP_STATUS.notFound)
    }
  }
}

function decodeRequestPathname(rawUrl: string): string | null {
  try {
    const parsed = new URL(rawUrl, `http://${LOOPBACK_HOST}`)
    const decoded = decodeURIComponent(parsed.pathname)
    return decoded.includes('\0') ? null : decoded
  } catch {
    return null
  }
}

function resolveContainedPath(root: string, decodedPathname: string): string | null {
  const relativePath = decodedPathname.startsWith('/') ? decodedPathname.slice(1) : decodedPathname
  const candidate = resolve(root, relativePath)
  const rootPrefix = root.endsWith(sep) ? root : `${root}${sep}`
  if (candidate !== root && !candidate.startsWith(rootPrefix)) return null
  return candidate
}

async function resolveServedFile(
  candidate: string,
  indexPath: string,
  decodedPathname: string,
): Promise<{ readonly filePath: string; readonly contentType: string; readonly cacheControl: string } | null> {
  if (await isRegularFile(candidate)) {
    return {
      filePath: candidate,
      contentType: resolveContentType(decodedPathname, candidate),
      cacheControl: decodedPathname.startsWith(IMMUTABLE_ASSET_PREFIX)
        ? IMMUTABLE_CACHE_CONTROL
        : REVALIDATE_CACHE_CONTROL,
    }
  }
  if (!decodedPathname.startsWith(IMMUTABLE_ASSET_PREFIX) && extname(decodedPathname) === '') {
    return {
      filePath: indexPath,
      contentType: CONTENT_TYPES['.html']!,
      cacheControl: REVALIDATE_CACHE_CONTROL,
    }
  }
  return null
}

async function isRegularFile(filePath: string): Promise<boolean> {
  try {
    return (await stat(filePath)).isFile()
  } catch {
    return false
  }
}

function resolveContentType(decodedPathname: string, filePath: string): string {
  if (decodedPathname === NETWORK_DIRECTORY_PATH) {
    return CONTENT_TYPES['.json']!
  }
  return CONTENT_TYPES[extname(filePath).toLowerCase()] ?? 'application/octet-stream'
}

function sendEmptyResponse(response: ServerResponse, statusCode: number): void {
  response.writeHead(statusCode, { 'Content-Length': 0 })
  response.end()
}
