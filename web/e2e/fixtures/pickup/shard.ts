import { readFileSync } from 'node:fs'
import { expect } from '@playwright/test'

interface Snapshot {
  boot: string
  restores: number
  changes: number
  paused: number
}

// The isolated Worker exposes only aggregate evidence. Credentials are never
// sent by Chromium or to a redirect target.
export function shardProbe(endpoint: string, file: string) {
  const { PICKUP_PROBE_SECRET: secret } = JSON.parse(readFileSync(file, 'utf8')) as { PICKUP_PROBE_SECRET: string }
  if (!secret) throw new Error('Missing isolated Worker control credential')
  const control = (action: string) => fetch(endpoint + '/__test/pickup/' + action, {
    method: 'POST', headers: { Authorization: 'Bearer ' + secret },
    redirect: 'error', signal: AbortSignal.timeout(10_000),
  })
  const status = async () => {
    const reply = await control('status')
    if (!reply.ok) throw new Error('Shard probe unavailable: ' + reply.status)
    return await reply.json() as Snapshot
  }
  return {
    status,
    async interrupt(start: Snapshot) {
      const before = await status()
      console.info(JSON.stringify({
        event: 'cloudflare_pickup_idle', wakesWithLiveSockets: before.restores - start.restores,
        sqliteRowChanges: before.changes - start.changes,
      }))
      expect(before.changes).toBeGreaterThan(start.changes)
      // abort() normally interrupts the control request too. Only a new boot
      // and the CLI's subsequent lease resume are evidence that it worked.
      const response = await control('reset').catch(() => undefined)
      if (response) expect(response.status).toBeGreaterThanOrEqual(500)
      await expect.poll(async () => (await status()).boot).not.toBe(before.boot)
    },
    async pause() {
      expect((await control('pause')).status).toBe(204)
      expect((await status()).paused).toBe(1)
    },
  }
}
