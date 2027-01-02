import { get, type IncomingMessage, type ServerResponse } from 'node:http'
import { connect } from 'node:net'
import type { Duplex } from 'node:stream'

export const DISCOVERY_PATH = '/.well-known/windshare'
export const PICKUP_JOIN_PATH = '/v2/pairing/join'
const PICKUP_SENDER_PATH = '/v2/pairing/sender'

// The CLI and browser must authenticate the same public mount. Forward the
// native descriptor and opaque upgrades, leaving /v2/ws on its original port.
export class NativePickupProxy {
  readonly #relay: () => string
  readonly #tunnels = new Map<Duplex, string>()
  #requests = 0

  constructor(relay: () => string) {
    this.#relay = relay
  }

  get requests(): number {
    return this.#requests
  }

  serveDiscovery(response: ServerResponse): void {
    this.#requests++
    const url = new URL(DISCOVERY_PATH, this.#relay())
    url.protocol = 'http:'
    const upstream = get(url, reply => {
      response.writeHead(reply.statusCode!, reply.headers)
      reply.on('error', () => response.destroy()).pipe(response)
    })
    upstream.on('error', () => response.destroy())
    response.on('close', () => upstream.destroy())
  }

  readonly upgrade = (request: IncomingMessage, client: Duplex, head: Buffer) => {
    const path = request.url
    if (request.method !== 'GET' || (path !== PICKUP_SENDER_PATH && path !== PICKUP_JOIN_PATH)) {
      client.destroy()
      return
    }
    this.#requests++
    const { hostname, port } = new URL(this.#relay())
    const upstream = connect(Number(port), hostname)
    this.#tunnels.set(client, path)
    const close = () => {
      this.#tunnels.delete(client)
      upstream.destroy()
      client.destroy()
    }
    upstream.on('close', close).on('error', close)
    client.on('close', close).on('error', close)
    // Preserve Origin and the original handshake, including any coalesced bytes.
    const headers = request.rawHeaders
    upstream.write('GET ' + path + ' HTTP/1.1\r\n')
    for (let index = 0; index < headers.length; index += 2) {
      upstream.write(headers[index] + ': ' + headers[index + 1] + '\r\n')
    }
    upstream.write('\r\n')
    if (head.length) upstream.write(head)
    client.pipe(upstream).pipe(client)
  }

  interruptSender(): void {
    for (const [socket, path] of this.#tunnels) {
      if (path === PICKUP_SENDER_PATH) {
        socket.destroy()
        return
      }
    }
    throw new Error('No active pickup sender to interrupt')
  }

  close(): void {
    // Node's closeAllConnections excludes upgraded sockets.
    for (const socket of this.#tunnels.keys()) socket.destroy()
  }
}
