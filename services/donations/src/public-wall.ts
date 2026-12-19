import type { DonationsEnv } from './env'
import { sampleEdge, withinBurst } from './edge-admission'
import { getDonationWallStub } from './http'
import type { PublicWallReadResult } from './model'
import { requestSource } from './source'
import { matchesIfNoneMatch } from './wall-projection'

const REUSE_SECONDS = 5
const PUBLIC_WALL_CACHE_CONTROL = 'public, max-age=15, stale-while-revalidate=60'
type Snapshot = Extract<PublicWallReadResult, { notModified: false }>
interface WallCache {
  snapshot?: Snapshot
  readAt: number
}

// Only resolved public data crosses request contexts. Replacing the entry
// on mutation prevents an earlier in-flight read from undoing invalidation.
const walls = new WeakMap<DonationsEnv, WallCache>()

export function invalidateWall(env: DonationsEnv): void {
  walls.delete(env)
}

function refreshRequested(request: Request): boolean {
  const control = request.headers.get('Cache-Control') ?? ''
  return control.split(',').some(part => ['no-cache', 'no-store', 'max-age=0'].includes(part.trim().toLowerCase()))
    || request.headers.get('Pragma') === 'no-cache'
}

async function refreshAllowed(request: Request, env: DonationsEnv): Promise<boolean> {
  const source = requestSource(request, env.TRUSTED_PROXY_IPS)
  return source.ok && withinBurst(env, source.key, 'wall_refresh')
}

function wallResponse(result: Snapshot, validator: string | null, age: number): Response {
  const headers = new Headers({
    'Access-Control-Allow-Origin': '*',
    'Cache-Control': PUBLIC_WALL_CACHE_CONTROL,
    ETag: result.etag,
    'X-Content-Type-Options': 'nosniff',
  })
  if (age > 0) headers.set('Age', String(age))
  if (matchesIfNoneMatch(validator, result.etag)) return new Response(null, { status: 304, headers })
  headers.set('Content-Type', 'application/json; charset=utf-8')
  return new Response(result.json, { status: 200, headers })
}

export async function handlePublicWall(request: Request, env: DonationsEnv, now: number): Promise<Response> {
  const validator = request.headers.get('If-None-Match')
  const cache = walls.get(env) ?? { readAt: now }
  walls.set(env, cache)
  const prior = cache.snapshot
  const age = now - cache.readAt
  if (prior && age >= 0 && age < REUSE_SECONDS
    && !(refreshRequested(request) && await refreshAllowed(request, env))) {
    sampleEdge('wall', 'isolate')
    return wallResponse(prior, validator, age)
  }

  sampleEdge('wall', 'object')
  // Revalidate the isolate's own representation. Even a client's first
  // conditional request should leave a usable snapshot for the next reader.
  const result = await getDonationWallStub(env).getPublicWall(prior?.etag ?? null)
  const snapshot = result.notModified ? prior : result
  if (!snapshot || snapshot.etag !== result.etag) throw new Error('Wall revalidation lost its snapshot')
  if (walls.get(env) === cache) walls.set(env, { snapshot, readAt: now })
  return wallResponse(snapshot, validator, 0)
}
