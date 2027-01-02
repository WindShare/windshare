import release from '../../../../deploy/network/release.json'
import { declaredService, pickupRoute } from '../../network/contracts/pickup-route'
import { PairingFailure } from '../../transport/pairing/socket'
import type { PickupIntent } from '../browser-share/pickup-handoff'
import type { PickupLifetime } from './lifetime'

const DISCOVERY_MS = 5_000
const MAX_DISCOVERY_BYTES = 64 * 1024

async function readDocument(response: Response): Promise<unknown> {
  if (response.status !== 200 || response.redirected || !response.body) {
    void response.body?.cancel().catch(() => undefined)
    if (response.status === 429 || response.status === 503) throw new PairingFailure('busy')
    if (response.status === 404 || response.status === 410) return null
    throw new PairingFailure('network')
  }
  const reader = response.body.getReader()
  const decoder = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true })
  let remaining = MAX_DISCOVERY_BYTES
  let text = ''
  try {
    for (;;) {
      const chunk = await reader.read().catch(() => { throw new PairingFailure('network') })
      if (chunk.done) break
      remaining -= chunk.value.byteLength
      if (remaining < 0) return null
      text += decoder.decode(chunk.value, { stream: true })
    }
    return JSON.parse(text + decoder.decode()) as unknown
  } finally {
    void reader.cancel().catch(() => undefined)
    reader.releaseLock()
  }
}

export async function resolvePickup(
  pageURL: string, lifetime: PickupLifetime, intent: PickupIntent, request: typeof fetch = fetch,
): Promise<string> {
  const route = pickupRoute(pageURL, release)
  if (route.kind === 'pinned') return route.service
  lifetime.limit(DISCOVERY_MS)
  intent.record('pickup-discovery')
  const response = await request(route.url, {
    signal: lifetime.signal, mode: 'same-origin', credentials: 'omit', redirect: 'error',
    referrerPolicy: 'no-referrer', cache: 'no-store',
  }).catch(() => { throw new PairingFailure('network') })
  return declaredService(route, await readDocument(response))
}
