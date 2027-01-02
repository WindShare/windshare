import { mkdir, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { DirectProcess } from './direct-process'

const LISTENING = /^\{[^\r\n]*"event":"listening"[^\r\n]*\}$/mu

export async function startNativeRelay(
  binary: string, directory: string, origins: string[], operationId: string,
) {
  await mkdir(directory, { recursive: true })
  const configuration = join(directory, 'node.json')
  await writeFile(configuration, JSON.stringify({
    listen: '127.0.0.1:0', database: join(directory, 'relay.sqlite'),
    identity_file: join(directory, 'identity.json'),
    origins: { kind: 'allowlist', origins },
    stun: { udp_addresses: ['127.0.0.1:0'], admin_address: '127.0.0.1:0' },
    node: { services: { relay: true, stun: true }, relay_budget: null },
  }))
  const relay = new DirectProcess(binary, ['--config', configuration], {
    cwd: directory, operationId, disclosure: { stdout: 'private', stderr: 'safe' },
  })
  try {
    const ready = await relay.waitFor('stdout', LISTENING)
    const { endpoint } = JSON.parse(ready[0]) as { endpoint?: unknown }
    if (typeof endpoint !== 'string') throw new Error('Native relay readiness omitted its endpoint')
    const url = new URL(endpoint)
    if (url.pathname !== '/v2/ws') throw new Error('Unexpected native test relay path')
    return { relay, origin: url.origin }
  } catch (error) {
    await relay.stop()
    throw error
  }
}
