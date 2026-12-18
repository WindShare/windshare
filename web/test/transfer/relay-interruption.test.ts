import { readFileSync } from 'node:fs'
import { SenderStoppedError } from '../../src/session/runtime-types'
import { recoveryDecision, StaleShareInstanceError, type RecoveryDecision } from '../../src/receiver/recovery-failure'
import { describe, expect, it, vi } from 'vitest'
import { SelectionPolicy } from '../../src/catalog/selection'
import { byteRange } from '../../src/content/geometry'
import { RelayCandidates } from '../../src/receiver/relay-selection/candidates'
import { RelayRecovery } from '../../src/receiver/relay-selection/recovery'
import { RELAY_ERROR, type RelayErrorCode } from '../../src/transport/relay/protocol'
import { RelayReceiverError } from '../../src/transport/relay/receiver'
import { TransferJob } from '../../src/transfer/job'
import type { TransferOutputFile } from '../../src/transfer/output-port'
import { makeShareFixture, outputFile } from './share-fixture'

function rejection(code: RelayErrorCode): RelayReceiverError {
  return new RelayReceiverError('relay refused', { relayError: { code, retryAfterMilliseconds: 0 } })
}

describe('relay interruptions during resumable transfers', () => {
  const vectors = JSON.parse(readFileSync(new URL('../../../core/testvectors/receiver-recovery.json', import.meta.url), 'utf8')) as {
    reports: (keyof typeof RELAY_ERROR | 'timeout' | 'unresolved' | 'senderStopped')[]
    decision: 'ended' | 'retry' | 'refused'
    refusalReason?: 'access-denied' | 'rejected'
    progress: 'retain' | 'discard'
  }[]
  it.each(vectors)('settles written ranges after $reports', async ({ reports, decision, refusalReason, progress }) => {
    const known = reports.filter(report => report !== 'unresolved')
    const scope = { share: 'local', candidates: reports.map((_, i) => String(i)) }
    const recovery = new RelayRecovery(new RelayCandidates(known.map((_, i) => String(i)),
      reports.includes('unresolved') ? async () => 'incomplete' : undefined))
    let observed: RecoveryDecision | undefined
    const pause = vi.fn<TransferOutputFile['pause']>(async () => undefined)
    const abort = vi.fn(async () => undefined)
    const result = await new TransferJob({
      ...makeShareFixture([{ seed: 10, name: 'file', bytes: new Uint8Array(8) }]),
      selection: new SelectionPolicy(true).snapshot(),
      checkpointScopes: { original: scope, current: scope },
      broker: {
        readRange: async function* () {
          yield { offset: 0n, data: Uint8Array.of(1, 2, 3, 4) }
          await recovery.race(new AbortController().signal, async base => {
            const report = known[Number(base)]!
            if (report === 'timeout') throw new DOMException('timeout', 'TimeoutError')
            if (report === 'senderStopped') throw new SenderStoppedError()
            throw rejection(RELAY_ERROR[report])
          }, async () => undefined).catch((error: unknown) => {
            observed = recoveryDecision(error)
            throw error
          })
        },
      },
      output: {
        sessionId: 'partial-stop',
        capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
        openFile: async () => outputFile({ pause, abort }),
      },
    }).run()
    expect(observed?.kind).toBe(decision)
    if (refusalReason !== undefined) expect(observed).toEqual({ kind: 'refused', reason: refusalReason })
    const expected = progress === 'retain' ? 'paused' : 'failed'
    expect(result.status).toBe(expected)
    if (expected === 'paused') {
      expect(pause).toHaveBeenCalledWith([byteRange(0n, 4n)])
      expect(abort).not.toHaveBeenCalled()
    } else {
      expect(abort).toHaveBeenCalledOnce()
      expect(pause).not.toHaveBeenCalled()
    }
  })

  it.each([RELAY_ERROR.accessDenied, RELAY_ERROR.malformed])('surfaces refusal %i when there is nothing to resume', async code => {
    const error = rejection(code)
    const result = await new TransferJob({
      ...makeShareFixture([{ seed: 10, name: 'file', bytes: new Uint8Array(8) }]),
      selection: new SelectionPolicy(true).snapshot(),
      revisions: { open: async () => { throw error } },
      output: {
        sessionId: 'empty',
        capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
        openFile: async () => { throw new Error('unexpected writer') },
      },
    }).run()
    expect(result).toMatchObject({ status: 'failed', error })
  })

  it('pauses a resumed writer when the stopped link omits an original relay', async () => {
    const pause = vi.fn<TransferOutputFile['pause']>(async () => undefined)
    const abort = vi.fn(async () => undefined)
    const result = await new TransferJob({
      ...makeShareFixture([{ seed: 10, name: 'file', bytes: new Uint8Array(8) }]),
      selection: new SelectionPolicy(true).snapshot(),
      checkpointScopes: {
        original: { share: 'local', candidates: ['a', 'b'] },
        current: { share: 'local', candidates: ['a'] },
      },
      broker: {
        readRange: async function* () {
          yield { offset: 0n, data: Uint8Array.of(1, 2, 3, 4) }
          await new RelayRecovery(['a']).race(new AbortController().signal,
            async () => { throw rejection(RELAY_ERROR.stopped) }, async () => undefined)
        },
      },
      output: {
        sessionId: 'narrowed',
        capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
        openFile: async () => outputFile({ pause, abort }),
      },
    }).run()
    expect(result).toMatchObject({
      status: 'paused', interruptedOutput: { action: 'retain', reason: 'unverified-relay-coverage' },
    })
    expect(pause).toHaveBeenCalledWith([byteRange(0n, 4n)])
    expect(abort).not.toHaveBeenCalled()
  })

  it('preserves the original checkpoint when a new descriptor conflicts with the active session', async () => {
    const pause = vi.fn<TransferOutputFile['pause']>(async () => undefined)
    const result = await new TransferJob({
      ...makeShareFixture([{ seed: 10, name: 'file', bytes: new Uint8Array(8) }]),
      selection: new SelectionPolicy(true).snapshot(),
      broker: {
        readRange: async function* () {
          yield { offset: 0n, data: Uint8Array.of(1, 2, 3, 4) }
          throw new StaleShareInstanceError('different descriptor')
        },
      },
      output: {
        sessionId: 'descriptor-conflict',
        capabilities: { maxConcurrentFiles: 1, resumable: true, partialOutput: true },
        openFile: async () => outputFile({ pause }),
      },
    }).run()
    expect(result).toMatchObject({
      status: 'paused', interruptedOutput: { action: 'retain', reason: 'share-replaced' },
    })
    expect(pause).toHaveBeenCalledWith([byteRange(0n, 4n)])
  })

  it('checkpoints a sibling when another file loses relay access before opening', async () => {
    const fixture = makeShareFixture([10, 11].map(seed => ({ seed, name: String(seed), bytes: new Uint8Array(8) })))
    let written!: () => void
    const firstWrite = new Promise<void>(resolve => { written = resolve })
    const pause = vi.fn<TransferOutputFile['pause']>(async () => undefined)
    const abort = vi.fn(async () => undefined)
    const result = await new TransferJob({
      ...fixture,
      selection: new SelectionPolicy(true).snapshot(),
      revisions: {
        open: async fileId => {
          if (fileId[0] === 10) return fixture.revisions.open(fileId)
          await firstWrite
          throw rejection(RELAY_ERROR.accessDenied)
        },
      },
      broker: {
        readRange: async function* (_descriptor, _leaseId, _span, options) {
          yield { offset: 0n, data: Uint8Array.of(1, 2, 3, 4) }
          written()
          await new Promise<void>(resolve => options?.signal?.addEventListener('abort', () => resolve(), { once: true }))
          options?.signal?.throwIfAborted()
        },
      },
      output: {
        sessionId: 'sibling-denied',
        capabilities: { maxConcurrentFiles: 2, resumable: true, partialOutput: true },
        openFile: async () => outputFile({ pause, abort }),
      },
    }).run()
    expect(result.status).toBe('paused')
    expect(result.failedFiles).toBe(0n)
    expect(pause).toHaveBeenCalledWith([byteRange(0n, 4n)])
    expect(abort).not.toHaveBeenCalled()
  })
})
