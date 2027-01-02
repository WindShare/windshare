import type { Page } from '@playwright/test'
import { parseJoinEvent } from '../../../src/pairing/wire'
import { DISCOVERY_PATH, PICKUP_JOIN_PATH } from './native-proxy'

const RELAY_PATH = '/v2/ws'

export function observeTraffic(page: Page, deployment?: URL) {
  const traffic = { discoveries: 0, pickups: 0, refusals: 0, relayConnections: 0, pairingWorkers: 0, offsite: 0 }
  page.on('request', request => {
    const url = new URL(request.url())
    if (url.pathname !== DISCOVERY_PATH) return
    traffic.discoveries++
    if (deployment && url.origin !== deployment.origin) traffic.offsite++
  })
  page.on('worker', worker => {
    if (worker.url().includes('receiver-worker')) traffic.pairingWorkers++
  })
  page.on('websocket', socket => {
    const { host, pathname: path } = new URL(socket.url())
    if (deployment && host !== deployment.host) traffic.offsite++
    if (path === RELAY_PATH) traffic.relayConnections++
    if (path !== PICKUP_JOIN_PATH) return
    traffic.pickups++
    socket.on('framereceived', ({ payload }) => {
      if (!Buffer.isBuffer(payload)) return
      const event = parseJoinEvent(payload)
      if (event.kind === 'refused' && event.reason === 'unavailable') traffic.refusals++
    })
  })
  return traffic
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
  }, RELAY_PATH)
}
