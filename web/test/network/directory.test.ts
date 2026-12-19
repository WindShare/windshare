import { readFileSync } from 'node:fs'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { BuiltinNetwork } from '../../src/application/network/builtin'
import { resolveLinkRelays } from '../../src/application/network/resolve'
import { encodeSuite02CapabilityKey } from '../../src/crypto/suite02-link'
import { MemoryDirectoryCache } from '../../src/network/directory-cache'
import { NetworkDirectory, type DirectoryObservation } from '../../src/network/directory'
import { rejectRollback, usableDirectory, verifyDirectory, type NetworkRoot } from '../../src/network/contracts/node-directory'

const vectors = JSON.parse(readFileSync(new URL('../../../testdata/network/directory.json', import.meta.url), 'utf8')) as {
  network: string; now: string; roots: NetworkRoot[]; entries: { name: string; envelope: unknown; valid: boolean }[]
}
function envelope(name: string): string { return JSON.stringify(vectors.entries.find(entry => entry.name === name)!.envelope) }
const verify = (name: string) => verifyDirectory(envelope(name), vectors.network, vectors.roots)
const now = Date.parse(vectors.now)
const directories: NetworkDirectory[] = []
afterEach(() => { for (const directory of directories.splice(0)) directory.close() })

describe('root-authorized network directory', () => {
  for (const vector of vectors.entries) it(`shares Go exact-byte vector: ${vector.name}`, async () => {
    if (vector.valid) expect((await verify(vector.name)).cursor.generation).toBeGreaterThan(0)
    else await expect(verify(vector.name)).rejects.toThrow()
  })
  it('preserves generation history after expiry and rejects serial rollback', async () => {
    const first = await verify('valid'), old = await verify('older_serial'), rotated = await verify('new_generation')
    expect(() => rejectRollback(first.cursor, old.cursor)).toThrow()
    expect(() => rejectRollback(first.cursor, rotated.cursor)).not.toThrow()
    const expired = await verify('expired_generation')
    expect(usableDirectory(expired, now + 8 * 86400_000)).toBe(false)
    expect(() => rejectRollback(expired.cursor, rotated.cursor)).toThrow()
  })
  it('retains alias tombstones through removal and root-authorized generations', async () => {
    const cache = new MemoryDirectoryCache()
    await cache.commit(await verify('valid'))
    await cache.commit(await verify('draining'))
    await cache.commit(await verify('removed'))
    await expect(cache.commit(await verify('reassigned'))).rejects.toThrow('alias reassigned')
    expect((await cache.load())!.aliases.jp1).toBe('wss://jp1.example/v2/ws')
  })
  it('races cache commits against the same durable cursor', async () => {
    const cache = new MemoryDirectoryCache()
    const current = await verify('new_generation'), old = await verify('valid')
    const results = await Promise.allSettled([cache.commit(current), cache.commit(old)])
    expect(results.map(result => result.status)).toEqual(['fulfilled', 'rejected'])
    expect((await cache.load())!.cursor.generation).toBe(2)
  })
  it('can start a fresh request after mirror ordering throws before any fetch', async () => {
    let interrupted = true
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots, now: () => now,
      cache: new MemoryDirectoryCache(), mirrors: ['https://first.example', 'https://second.example'],
      random: () => {
        if (interrupted) throw new Error('interrupted')
        return 0
      },
      fetch: async () => new Response(envelope('valid')),
    })
    directories.push(directory)
    await expect(directory.refresh(['missing'])).rejects.toThrow('interrupted')
    interrupted = false
    await directory.refresh(['jp1'])
    expect(directory.snapshot?.nodes[0]?.alias).toBe('jp1')
  })
  it('refreshes same-origin first, shares one operation and falls back after rejected bytes', async () => {
    const calls: string[] = []
    const observations: string[] = []
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots, embedded: envelope('valid'),
      origin: 'https://ws.ourworld.top', mirrors: ['https://mirror.example/directory', 'https://ws.ourworld.top/.well-known/windshare-network'], now: () => now,
      cache: new MemoryDirectoryCache(), observe: value => observations.push(value.transition),
      fetch: async input => { calls.push(String(input)); return new Response(envelope(calls.length === 1 ? 'bad_signature' : 'new_generation')) },
    })
    directories.push(directory)
    const publishedGenerations: number[] = []
    directory.observeSnapshot(() => publishedGenerations.push(directory.snapshot!.cursor.generation))
    await Promise.all([directory.refresh(), directory.refresh()])
    expect(calls).toEqual(['https://ws.ourworld.top/.well-known/windshare-network', 'https://mirror.example/directory'])
    expect(observations).toEqual(['rejected', 'accepted'])
    expect(publishedGenerations).toEqual([1, 2])
    expect(directory.snapshot!.cursor.generation).toBe(2)
  })
  it('adds missing aliases to an in-flight startup pass, skips cold fallback after live success, and falls back only on total live outage', async () => {
    const cold = 'https://release-asset.example/directory'
    const live = ['https://ws.ourworld.top/directory', 'https://windshare.cc/directory']
    const requests: string[] = []
    const observations: DirectoryObservation[] = []
    let release!: (response: Response) => void
    let began!: () => void
    let liveDown = false
    const entered = new Promise<void>(resolve => { began = resolve })
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots,
      mirrors: live, fallbackMirrors: [cold], random: () => 0.99, now: () => now, cache: new MemoryDirectoryCache(),
      observe: value => observations.push(value),
      fetch: input => {
        const url = String(input)
        requests.push(url)
        if (requests.length === 1) { began(); return new Promise<Response>(resolve => { release = resolve }) }
        if (liveDown && url !== cold) return Promise.reject(new Error('live mirror outage'))
        return Promise.resolve(new Response(envelope('reassigned')))
      },
    })
    directories.push(directory)
    directory.startUpdates()
    await entered
    const target = directory.refresh(['jp1'])
    release(new Response(envelope('removed')))
    await target
    expect(requests).toEqual(live)
    expect(directory.snapshot?.nodes[0]?.alias).toBe('jp1')
    // Missing aliases must not probe cold fallbacks once a live mirror has succeeded.
    await directory.refresh(['missing'])
    expect(requests.slice(2)).toEqual(live)
    await directory.refresh()
    expect(requests.slice(4)).toEqual([live[0]])
    // Only when every live mirror fails should a refresh fall back to the cold tier.
    liveDown = true
    await directory.refresh()
    expect(requests.slice(5)).toEqual([...live, cold])
    expect(observations.at(-1)).toMatchObject({ transition: 'accepted', mirror: cold, tier: 'fallback' })
  })
  it('emits a verified local alias while another alias is still waiting on the network', async () => {
    let finish!: (value: Response) => void
    const pending = new Promise<Response>(resolve => { finish = resolve })
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots, embedded: envelope('valid'),
      mirrors: ['https://mirror.example/directory'], now: () => now, cache: new MemoryDirectoryCache(), fetch: () => pending })
    directories.push(directory)
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16), new Uint8Array(16))
    const known = 'https://explicit.example'
    const candidates = resolveLinkRelays({ ...key, relays: [known], nodeAliases: ['jp1', 'missing'] }, directory)
    expect(candidates.bases).toContain(known)
    await directory.localVerification
    expect(candidates.bases).toEqual([known, 'https://jp1.example'])
    expect(candidates.expanding).toBe(true)
    finish(new Response(envelope('new_generation')))
    await expect(candidates.all()).resolves.toEqual([known, 'https://jp1.example'])
  })
  it('publishes only the authoritative initial snapshot when the release seed supersedes the cache', async () => {
    const cache = new MemoryDirectoryCache()
    await cache.commit(await verify('valid'))
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots, embedded: envelope('new_generation'),
      mirrors: [], now: () => now, cache,
    })
    directories.push(directory)
    const publishedGenerations: number[] = []
    directory.observeSnapshot(() => publishedGenerations.push(directory.snapshot!.cursor.generation))

    await directory.localVerification
    expect(publishedGenerations).toEqual([2])
  })
  it('resolves an alias-only link and keeps refreshing when IndexedDB access is denied', async () => {
    const key = await encodeSuite02CapabilityKey(new Uint8Array(16), new Uint8Array(16))
    const denial = new DOMException('Storage access denied', 'SecurityError')
    const open = vi.fn(() => { throw denial })
    vi.stubGlobal('indexedDB', { open })
    const observations: DirectoryObservation[] = []
    const fetch = vi.fn(async () => new Response(envelope('new_generation')))
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots, embedded: envelope('valid'),
      mirrors: ['https://mirror.example/directory'], now: () => now, fetch, observe: value => observations.push(value),
    })
    directories.push(directory)

    const candidates = resolveLinkRelays({ ...key, relays: [], nodeAliases: ['jp1'] }, directory)
    await expect(candidates.all()).resolves.toEqual(['https://jp1.example'])
    await directory.refresh()
    expect(directory.snapshot?.cursor.generation).toBe(2)
    expect(open).toHaveBeenCalledTimes(1)
    expect(fetch).toHaveBeenCalled()
    expect(observations[0]).toMatchObject({ transition: 'storage_fallback', failure: denial })
  })
  it('preserves a database open failure without an explicit storage policy denial', async () => {
    const failure = new DOMException('Failed to open the backing store', 'UnknownError')
    vi.stubGlobal('indexedDB', { open: () => { throw failure } })
    const fetch = vi.fn()
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots, embedded: envelope('valid'),
      mirrors: ['https://mirror.example/directory'], now: () => now, fetch,
    })
    directories.push(directory)

    await expect(directory.localVerification).rejects.toBe(failure)
    await expect(directory.refresh()).rejects.toBe(failure)
    expect(directory.snapshot).toBeUndefined()
    expect(fetch).not.toHaveBeenCalled()
  })
  it('keeps an expired higher generation instead of reviving an older release seed', async () => {
    const cache = new MemoryDirectoryCache()
    await cache.commit(await verify('expired_generation'))
    let calls = 0
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots, embedded: envelope('valid'),
      mirrors: ['https://mirror.example/directory'], now: () => now + 8 * 86400_000, cache,
      fetch: async () => { calls++; return new Response(envelope('valid')) },
    })
    directories.push(directory)
    await expect(directory.refresh()).rejects.toThrow()
    await expect(directory.refresh()).rejects.toThrow('backoff')
    expect(calls).toBe(1)
    expect(directory.snapshot).toBeUndefined()
    expect((await cache.load())!.cursor.generation).toBe(4)
  })
  it('does not spend a mirror slot on an unconfigured self-hosted origin and deduplicates equal-cursor commits', async () => {
    const mirrors = [
      'https://ws.ourworld.top/.well-known/windshare-network',
      'https://windshare.cc/.well-known/windshare-network',
    ]
    const calls: string[] = []
    const cache = new MemoryDirectoryCache()
    const commitSpy = vi.spyOn(cache, 'commit')
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots, origin: 'https://self-hosted.example',
      mirrors, fallbackMirrors: ['https://release-asset.example/windshare-network.json'], random: () => 0.99, now: () => now, cache,
      fetch: async input => { calls.push(String(input)); return new Response(envelope('valid')) },
    })
    directories.push(directory)
    await directory.refresh(['missing'])
    expect(calls).toEqual(mirrors)
    expect(commitSpy).toHaveBeenCalledTimes(1)
  })
  it('bounds combined live and fallback mirror counts and keeps built-in browser release free of non-CORS release assets', async () => {
    expect(() => new NetworkDirectory({
      network: vectors.network,
      roots: vectors.roots,
      mirrors: ['https://m1.example', 'https://m2.example', 'https://m3.example', 'https://m4.example', 'https://m5.example', 'https://m6.example'],
      fallbackMirrors: ['https://f1.example', 'https://f2.example', 'https://f3.example'],
      cache: new MemoryDirectoryCache(),
    })).toThrow('Too many network mirrors')

    const requests: string[] = []
    const cache = new MemoryDirectoryCache()
    const load = vi.spyOn(cache, 'load')
    const network = new BuiltinNetwork(undefined, {
      directory: {
        cache,
        origin: 'https://self-hosted.example',
        fetch: async input => {
          requests.push(String(input))
          throw new Error('offline')
        },
      },
    })
    try {
      const key = await encodeSuite02CapabilityKey(new Uint8Array(16), new Uint8Array(16))
      const selfHosted = network.resolve({ ...key, relays: ['https://self-hosted.example'], nodeAliases: [] })
      expect(await selfHosted.all()).toEqual(['https://self-hosted.example'])
      expect(load).not.toHaveBeenCalled()
      expect(requests).toEqual([])
      const candidates = network.resolve({ ...key, relays: [], nodeAliases: ['missing-node'] })
      await expect(candidates.all()).rejects.toThrow()
      expect(requests.length).toBeGreaterThanOrEqual(2)
      expect(requests.every(url => !url.toLowerCase().includes('github.com'))).toBe(true)
    } finally {
      network.close()
    }
  })
  it('joins an in-flight retry even if the wall clock steps backward during the request', async () => {
    let wallClock = now
    let monotonic = 1_000
    let attempt = 0
    let release!: (response: Response) => void
    let entered!: () => void
    const secondStarted = new Promise<void>(resolve => { entered = resolve })
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots,
      mirrors: ['https://mirror.example/directory'], now: () => wallClock, monotonicNow: () => monotonic,
      cache: new MemoryDirectoryCache(),
      fetch: () => {
        attempt++
        if (attempt === 1) return Promise.reject(new Error('offline'))
        entered()
        return new Promise<Response>(resolve => { release = resolve })
      },
    })
    directories.push(directory)
    await expect(directory.refresh()).rejects.toThrow('offline')
    monotonic += 30_000
    const retry = directory.refresh()
    await secondStarted
    // Wall-clock step backward during an active retry must still coalesce callers into it.
    wallClock -= 10_000
    const joined = directory.refresh(['jp1'])
    release(new Response(envelope('valid')))
    await Promise.all([retry, joined])
    expect(attempt).toBe(2)
    expect(directory.snapshot?.nodes[0]?.alias).toBe('jp1')
  })
  it('keeps scheduled backoff retries running when the wall clock steps backward or forward', async () => {
    vi.useFakeTimers()
    try {
      let wallClock = now
      let attempt = 0
      const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots,
        mirrors: ['https://mirror.example/directory'], now: () => wallClock, cache: new MemoryDirectoryCache(),
        fetch: async () => {
          attempt++
          if (attempt === 1) throw new Error('offline')
          return new Response(envelope('valid'))
        },
      })
      directories.push(directory)
      await expect(directory.refresh()).rejects.toThrow('offline')
      // Wall-clock jump forward must not bypass monotonic backoff.
      wallClock += 3_600_000
      await expect(directory.refresh()).rejects.toThrow('backoff')
      // Wall-clock step backward before the scheduled timer fires must not stall recovery.
      wallClock = now - 600_000
      const published = new Promise<void>(resolve => { directory.observeSnapshot(resolve) })
      await vi.advanceTimersByTimeAsync(30_000)
      expect(attempt).toBe(2)
      await published
      expect(directory.snapshot?.nodes[0]?.alias).toBe('jp1')
    } finally {
      vi.useRealTimers()
    }
  })
  it('reschedules background backoff when a timer wakes ahead of the monotonic deadline', async () => {
    vi.useFakeTimers()
    try {
      let monotonic = 1_000
      let attempt = 0
      const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots,
        mirrors: ['https://mirror.example/directory'], now: () => now, monotonicNow: () => monotonic,
        cache: new MemoryDirectoryCache(),
        fetch: async () => {
          attempt++
          if (attempt === 1) throw new Error('offline')
          return new Response(envelope('valid'))
        },
      })
      directories.push(directory)
      await expect(directory.refresh()).rejects.toThrow('offline')
      monotonic = 30_995
      await vi.advanceTimersByTimeAsync(30_000)
      expect(attempt).toBe(1)
      const published = new Promise<void>(resolve => { directory.observeSnapshot(resolve) })
      monotonic = 31_000
      await vi.advanceTimersByTimeAsync(5)
      expect(attempt).toBe(2)
      await published
      expect(directory.snapshot?.nodes[0]?.alias).toBe('jp1')
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('network directory recovery and alias retries', () => {
  it('allows explicit refresh and browser online recovery to clear backoff while keeping automatic backoff intact', async () => {
    const online = new EventTarget()
    vi.stubGlobal('addEventListener', online.addEventListener.bind(online))
    vi.stubGlobal('removeEventListener', online.removeEventListener.bind(online))
    try {
      const monotonic = 1_000
      let offline = true
      let calls = 0
      const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots,
        mirrors: ['https://mirror.example/directory'], now: () => now, monotonicNow: () => monotonic,
        cache: new MemoryDirectoryCache(),
        fetch: async () => {
          calls++
          if (offline) throw new Error('offline')
          return new Response(envelope('valid'))
        },
      })
      directories.push(directory)
      await expect(directory.refresh()).rejects.toThrow('offline')
      expect(calls).toBe(1)
      await expect(directory.refresh(['jp1'])).rejects.toThrow('backoff')
      expect(calls).toBe(1)

      offline = false
      await directory.refresh(['jp1'], { explicit: true })
      expect(calls).toBe(2)
      expect(directory.snapshot?.nodes[0]?.alias).toBe('jp1')

      // Healthy directories must not spend mirror fetches on routine online events.
      online.dispatchEvent(new Event('online'))
      await Promise.resolve()
      expect(calls).toBe(2)

      // Enter failure backoff again, then recover immediately on browser online.
      offline = true
      await expect(directory.refresh()).rejects.toThrow('offline')
      expect(calls).toBe(3)
      await expect(directory.refresh()).rejects.toThrow('backoff')

      offline = false
      online.dispatchEvent(new Event('online'))
      await vi.waitFor(() => expect(calls).toBe(4))
      await directory.refresh()
      expect(calls).toBe(5)

      directory.close()
      online.dispatchEvent(new Event('online'))
      await Promise.resolve()
      expect(calls).toBe(5)
    } finally {
      vi.unstubAllGlobals()
    }
  })
  it('does not apply stale backoff when browser online fires during an in-flight offline failure', async () => {
    const online = new EventTarget()
    vi.stubGlobal('addEventListener', online.addEventListener.bind(online))
    vi.stubGlobal('removeEventListener', online.removeEventListener.bind(online))
    try {
      let rejectFirst!: (error: unknown) => void
      let enteredFirst!: () => void
      const firstStarted = new Promise<void>(resolve => { enteredFirst = resolve })
      let calls = 0
      const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots,
        mirrors: ['https://mirror.example/directory'], now: () => now, monotonicNow: () => 1_000,
        cache: new MemoryDirectoryCache(),
        fetch: () => {
          calls++
          if (calls === 1) {
            enteredFirst()
            return new Promise<Response>((_resolve, reject) => { rejectFirst = reject })
          }
          return Promise.resolve(new Response(envelope('valid')))
        },
      })
      directories.push(directory)
      const first = directory.refresh(['jp1'])
      await firstStarted
      online.dispatchEvent(new Event('online'))
      rejectFirst(new Error('offline before reconnect'))
      await expect(first).rejects.toThrow('offline before reconnect')
      // Stale failure from before the online event must not enter backoff.
      await directory.refresh(['jp1'])
      expect(calls).toBe(2)
      expect(directory.snapshot?.nodes[0]?.alias).toBe('jp1')
    } finally {
      vi.unstubAllGlobals()
    }
  })
  it('recovers unknown aliases on explicit retry without re-querying mirrors for absent aliases during automatic retries', async () => {
    const monotonic = 1_000
    let offline = true
    let calls = 0
    const directory = new NetworkDirectory({ network: vectors.network, roots: vectors.roots,
      mirrors: ['https://mirror.example/directory'], now: () => now, monotonicNow: () => monotonic,
      cache: new MemoryDirectoryCache(),
      fetch: async () => {
        calls++
        if (offline) throw new Error('offline')
        return new Response(envelope('valid'))
      },
    })
    directories.push(directory)
    await expect(directory.refresh()).rejects.toThrow('offline')
    expect(calls).toBe(1)

    const key = await encodeSuite02CapabilityKey(new Uint8Array(16), new Uint8Array(16))
    const candidates = resolveLinkRelays({ ...key, relays: [], nodeAliases: ['jp1'] }, directory)
    // Opening the link performs one explicit probe; still offline, so it enters backoff.
    await expect(candidates.all()).rejects.toThrow('offline')
    expect(calls).toBe(2)
    // Automatic retries stay gated by backoff without hammering mirrors.
    await expect(candidates.all()).rejects.toThrow('backoff')
    expect(calls).toBe(2)

    // Network comes back inside backoff; an explicit retry recovers immediately.
    offline = false
    await expect(candidates.all({ explicit: true })).resolves.toEqual(['https://jp1.example'])
    expect(calls).toBe(3)
    // Once all aliases resolve, later calls do not hit mirrors again.
    await expect(candidates.all({ explicit: true })).resolves.toEqual(['https://jp1.example'])
    expect(calls).toBe(3)

    // A genuinely absent alias queries mirrors once, skips automatic retries on the same snapshot,
    // and probes again only on an explicit retry.
    const absent = resolveLinkRelays({ ...key, relays: [], nodeAliases: ['ghost'] }, directory)
    await expect(absent.all()).rejects.toThrow('No known relay endpoints')
    expect(calls).toBe(4)
    await expect(absent.all()).rejects.toThrow('No known relay endpoints')
    expect(calls).toBe(4)
    await expect(absent.all({ explicit: true })).rejects.toThrow('No known relay endpoints')
    expect(calls).toBe(5)
  })
})
