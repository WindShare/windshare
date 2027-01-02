import type { Page } from '@playwright/test'
import { canonicalPairingEndpoint } from '../../../src/network/contracts/pairing-endpoint'
import { RELAY_WEBSOCKET_PATH } from '../../../src/network/contracts/relay-endpoint'
import { parseJoinEvent } from '../../../src/pairing/wire'
import { DISCOVERY_PATH } from './native-proxy'

export interface PickupRoutes {
  readonly pairing: string
  readonly relay: string
  readonly discovery?: string
  readonly clientAsset?: string
}

export function observeTraffic(page: Page, routes: PickupRoutes) {
  const { joinURL } = canonicalPairingEndpoint(routes.pairing)
  const relay = new URL(routes.relay + RELAY_WEBSOCKET_PATH)
  relay.protocol = relay.protocol.replace('http', 'ws')
  const traffic = {
    discoveries: 0, pickups: 0, refusals: 0, relayConnections: 0, pairingWorkers: 0, clientLoads: 0, unexpected: 0,
  }
  page.on('request', request => {
    const url = new URL(request.url())
    if (url.pathname === routes.clientAsset) traffic.clientLoads++
    if (url.href.startsWith(routes.pairing + '/') && request.resourceType() !== 'websocket') traffic.unexpected++
    if (url.pathname !== DISCOVERY_PATH) return
    traffic.discoveries++
    if (url.href !== routes.discovery) traffic.unexpected++
  })
  page.on('worker', worker => {
    if (worker.url().includes('receiver-worker')) traffic.pairingWorkers++
  })
  page.on('websocket', socket => {
    const url = new URL(socket.url())
    // A share route can add a query to the relay, never to a pairing join.
    if (url.origin === relay.origin && url.pathname === relay.pathname) {
      traffic.relayConnections++
      return
    }
    if (url.href !== joinURL) {
      traffic.unexpected++
      return
    }
    traffic.pickups++
    socket.on('framereceived', ({ payload }) => {
      if (!Buffer.isBuffer(payload)) return
      const event = parseJoinEvent(payload)
      if (event.kind === 'refused' && event.reason === 'unavailable') traffic.refusals++
    })
  })
  return traffic
}

// Simulate abandoning a real pickup once the sender has answered. The client
// must never receive the answer or send its proof on this connection.
export async function interruptPickup(page: Page, routes: PickupRoutes) {
  const { joinURL } = canonicalPairingEndpoint(routes.pairing)
  await page.routeWebSocket(joinURL, client => {
    const server = client.connectToServer()
    server.onMessage(async () => {
      await Promise.all([server.close(), client.close()])
    })
  })
}

export async function interruptFirstJoin(page: Page) {
  // Drop exactly the first formal JOIN. The authenticated relay address must
  // stay intact and the pairing receipt must still reach the real sender.
  await page.addInitScript(relayPath => {
    let dropped = false
    window.WebSocket = class extends WebSocket {
      override send(data: Parameters<WebSocket['send']>[0]) {
        const join = 'WS2J'
        if (!dropped && new URL(this.url).pathname === relayPath && ArrayBuffer.isView(data) &&
            data.byteLength >= join.length &&
            new TextDecoder().decode(new Uint8Array(data.buffer, data.byteOffset, join.length)) === join) {
          dropped = true
          performance.mark('test:interrupted-join')
          this.close()
          return
        }
        super.send(data)
      }
    }
  }, RELAY_WEBSOCKET_PATH)
}
