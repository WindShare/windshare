import { describe, expect, it } from 'vitest'

import { encodeBody, encodeMessage, MESSAGE_KIND, OPERATION_RETRY_REASON, validateSenderControlBody } from '../../src/session/message'
import type { ProtocolTraceEvent } from '../../src/session/diagnostics'
import { createProtocolSessionIdentity } from '../../src/session/identities'
import { MAXIMUM_PEER_CANDIDATES } from '../../src/session/operation-continuation'
import {
  MAXIMUM_ACTIVE_OPERATIONS,
  MAXIMUM_RECENT_TOMBSTONES,
  SESSION_CONTROL_BACKLOG,
  OperationRouter,
} from '../../src/session/operation-router'
import { OperationRetryError, SenderStoppedError } from '../../src/session/runtime-types'

const EMPTY_REQUEST_BODY = encodeBody([])
const EXACT_CANDIDATE_REPLAY_STRESS_COUNT = 300

function identity(first: number): Uint8Array<ArrayBuffer> {
  const value = new Uint8Array(16)
  value[0] = first
  return value
}

describe('v2 operation replay ownership', () => {
  it('emits closed response and settlement facts with typed lane correlation', async () => {
    const events: ProtocolTraceEvent[] = []
    const router = new OperationRouter(
      () => undefined,
      {
        protocolSessionIdentity: createProtocolSessionIdentity(identity(18)),
        trace: { current: (event) => events.push(event) },
      },
    )

    const operationId = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY).id

    await router.route(
      encodeMessage(MESSAGE_KIND.catalogResult, operationId, EMPTY_REQUEST_BODY),
      4,
      0,
    )

    expect(events).toHaveLength(2)
    expect(events[0]).toMatchObject({
      eventName: 'protocol_operation',
      transition: 'response_received',
      requestKind: 'list_children',
      responseKind: 'catalog_result',
      correlation: {
        protocolSessionId: { kind: 'protocol_session', byteLength: 16 },
        protocolOperationId: { kind: 'protocol_operation', value: operationId },
        lane: { id: 4, epoch: 0 },
      },
    })
    expect(events[1]).toMatchObject({
      eventName: 'protocol_operation',
      transition: 'settled',
      requestKind: 'list_children',
      settlement: 'remote_final',
    })
    expect(Object.keys(events[1]!).sort()).toEqual([
      'correlation',
      'eventName',
      'requestKind',
      'settlement',
      'transition',
    ])
  })

  it('captures authenticated peer failure before delivery and emits it without provider detail', async () => {
    const events: ProtocolTraceEvent[] = []
    const router = new OperationRouter(
      () => undefined,
      {
        protocolSessionIdentity: createProtocolSessionIdentity(identity(20)),
        trace: { current: (event) => events.push(event) },
      },
    )

    const peerPathId = identity(22)
    const attemptId = identity(23)
    const operation = router.create(
      MESSAGE_KIND.peerOffer,
      peerOfferBody(peerPathId, attemptId),
    )
    const operationId = operation.id
    const deliveredFailure = operation.next().then((message) => ({
      message,
      protocolFailure: router.protocolFailureFor(message),
    }))
    const providerDetail = 'provider detail must never be retained'
    const routed = router.route(operationError(operationId, 'peer', providerDetail, [peerPathId, attemptId, 1n]), 4, 0)

    const delivered = await deliveredFailure
    expect(delivered.protocolFailure).toMatchObject({ requestKind: 'peer_offer', correlation: {
        protocolSessionId: { kind: 'protocol_session', byteLength: 16 },
        protocolOperationId: { kind: 'protocol_operation', value: operationId },
        peerPathId: { kind: 'peer_path', byteLength: 16 },
        peerAttemptId: { kind: 'peer_attempt', byteLength: 16 },
        lane: { id: 4, epoch: 0 },
      }, content: { scope: 'peer', retryable: false } })
    expect(delivered.protocolFailure?.correlation.peerPathId?.copyBytes()).toEqual(peerPathId)
    expect(delivered.protocolFailure?.correlation.peerAttemptId?.copyBytes()).toEqual(attemptId)
    expect(JSON.stringify(delivered.protocolFailure)).not.toContain(providerDetail)
    await routed
    expect(events.filter((event) => event.eventName === 'protocol_operation').map((event) => event.transition)).toEqual([
      'response_received',
      'authenticated_failure',
      'settled',
    ])
    expect(events[1]).toMatchObject({
      eventName: 'protocol_operation',
      transition: 'authenticated_failure',
      protocolError: delivered.protocolFailure?.content,
      correlation: delivered.protocolFailure?.correlation,
    })
  })

  it('drops concurrent exact peer-answer replays before delivery without advancing multiplicity', async () => {
    const router = new OperationRouter(() => undefined)

    const peerPathId = identity(23)
    const attemptId = identity(24)
    const operation = router.create(
      MESSAGE_KIND.peerOffer,
      peerOfferBody(peerPathId, attemptId),
    )
    const operationId = operation.id
    const answer = peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=answer-a\r\n')
    const exactCopies = Array.from(
      { length: 32 },
      () => peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=answer-a\r\n'),
    )

    await expect(Promise.all(exactCopies.map((copy) => router.route(copy)))).resolves.toHaveLength(32)
    await expect(operation.next()).resolves.toEqual(answer)

    const waiting = operation.next()
    const candidate = peerCandidate(operationId, peerPathId, attemptId, 1)
    await router.route(candidate)
    await expect(waiting).resolves.toEqual(candidate)

    const conflict = peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=answer-b\r\n')
    const interleaved = await Promise.allSettled([
      router.route(answer),
      router.route(conflict),
      router.route(answer),
    ])
    expect(interleaved.map((result) => result.status)).toEqual(['fulfilled', 'rejected', 'fulfilled'])
    expect(interleaved[1]).toMatchObject({
      status: 'rejected',
      reason: { scope: 'session' },
    })
    operation.close()
  })

  it('drops exact candidate replays before they consume the session backlog', async () => {
    const router = new OperationRouter(() => undefined)

    const peerPathId = identity(61)
    const attemptId = identity(62)
    const operation = router.create(
      MESSAGE_KIND.peerOffer,
      peerOfferBody(peerPathId, attemptId),
    )
    const operationId = operation.id
    const candidate = peerCandidate(operationId, peerPathId, attemptId, 1)

    const routed = await Promise.all(Array.from(
      { length: EXACT_CANDIDATE_REPLAY_STRESS_COUNT },
      () => router.route(candidate),
    ))
    expect(routed).toHaveLength(EXACT_CANDIDATE_REPLAY_STRESS_COUNT)
    await expect(operation.next()).resolves.toEqual(candidate)

    const answer = peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=after-replay\r\n')
    await router.route(answer)
    await expect(operation.next()).resolves.toEqual(answer)
    operation.close()
  })

  it('admits one overflow representative after the bounded unique candidate authority', async () => {
    const router = new OperationRouter(() => undefined)

    const peerPathId = identity(64)
    const attemptId = identity(65)
    const operation = router.create(
      MESSAGE_KIND.peerOffer,
      peerOfferBody(peerPathId, attemptId),
    )
    const operationId = operation.id
    const candidates = Array.from(
      { length: MAXIMUM_PEER_CANDIDATES + 1 },
      (_, index) => peerCandidate(operationId, peerPathId, attemptId, index + 1),
    )
    for (const candidate of candidates) await router.route(candidate)

    const overflow = candidates.at(-1)!
    await Promise.all(Array.from(
      { length: EXACT_CANDIDATE_REPLAY_STRESS_COUNT },
      () => router.route(overflow),
    ))
    await router.route(peerCandidate(operationId, peerPathId, attemptId, 66))

    const delivered = []
    for (let index = 0; index < candidates.length; index += 1) {
      delivered.push(await operation.next())
    }
    expect(delivered).toEqual(candidates)

    const answer = peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=after-overflow\r\n')
    await router.route(answer)
    await expect(operation.next()).resolves.toEqual(answer)
    operation.close()
  })

  it('rolls back a candidate reservation when global queue admission rejects it', async () => {
    const router = new OperationRouter(() => undefined)

    const blocker = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY)
    const blockerId = blocker.id
    const progress = scanProgress(blockerId, identity(68))
    for (let index = 0; index < SESSION_CONTROL_BACKLOG; index += 1) {
      await router.route(progress)
    }


    const peerPathId = identity(70)
    const attemptId = identity(71)
    const operation = router.create(
      MESSAGE_KIND.peerOffer,
      peerOfferBody(peerPathId, attemptId),
    )
    const operationId = operation.id
    const candidate = peerCandidate(operationId, peerPathId, attemptId, 1)
    await expect(router.route(candidate)).rejects.toMatchObject({ scope: 'session' })

    await expect(blocker.next()).resolves.toEqual(progress)
    await expect(router.route(candidate)).resolves.toBeUndefined()
    await expect(operation.next()).resolves.toEqual(candidate)
    blocker.close()
    operation.close()
  })

  it('retains a peer-answer fingerprint across remote finalization', async () => {
    const router = new OperationRouter(() => undefined)

    const peerPathId = identity(26)
    const attemptId = identity(27)
    const operation = router.create(
      MESSAGE_KIND.peerOffer,
      peerOfferBody(peerPathId, attemptId),
    )
    const operationId = operation.id
    const answer = peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=retained\r\n')
    await router.route(answer)
    await expect(operation.next()).resolves.toEqual(answer)
    const final = encodeMessage(
      MESSAGE_KIND.operationError,
      operationId,
      encodeBody(new Map<number, unknown>([
        [0, 3], [1, 5], [2, 0x5001], [3, false], [4, null], [5, 'negotiation failed'], [6, [peerPathId, attemptId, 1n, 0]],
      ])),
    )
    const raced = await Promise.allSettled([
      router.route(final),
      router.route(answer),
      router.route(peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=conflict\r\n')),
    ])
    expect(raced.map((result) => result.status)).toEqual(['fulfilled', 'fulfilled', 'rejected'])
    expect(raced[2]).toMatchObject({ status: 'rejected', reason: { scope: 'session' } })
    await expect(operation.next()).resolves.toEqual(final)

    await expect(router.route(answer)).resolves.toBeUndefined()
  })

  it('retains final fingerprints and never reissues an identity', async () => {
    const router = new OperationRouter(() => undefined)

    const operation = router.create(
      MESSAGE_KIND.openRevisions,
      EMPTY_REQUEST_BODY,
    )
    const operationId = operation.id
    const final = encodeMessage(
      MESSAGE_KIND.openResults,
      operationId,
      encodeBody(new Map<number, unknown>([[0, 1], [1, []]])),
    )

    await router.route(final)
    await expect(operation.next()).resolves.toEqual(final)
    const next = router.create(MESSAGE_KIND.openRevisions, EMPTY_REQUEST_BODY)
    expect(next.id).not.toEqual(operationId)
    next.close()
    await expect(router.route(final)).resolves.toBeUndefined()

    const conflict = encodeMessage(
      MESSAGE_KIND.openResults,
      operationId,
      encodeBody(new Map<number, unknown>([[0, 1], [1, [1]]])),
    )
    await expect(router.route(conflict)).rejects.toMatchObject({ scope: 'session' })
    const afterCollection = router.create(MESSAGE_KIND.openRevisions, EMPTY_REQUEST_BODY)
    expect(afterCollection.id).not.toEqual(operationId)
    expect(afterCollection.id).not.toEqual(next.id)
  })
})

describe('v2 operation tombstone and admission ownership', () => {
  it('drops retired peer traffic without reviving authority', async () => {
    const router = new OperationRouter(() => undefined)
    const path = identity(101)

    const attempt = identity(103)
    const oldIdOperation = router.create(MESSAGE_KIND.peerOffer, peerOfferBody(path, attempt))
    const oldId = oldIdOperation.id
    oldIdOperation.close()

    const current = router.create(MESSAGE_KIND.peerOffer, peerOfferBody(path, identity(105), 2n))
    const currentId = current.id

    await expect(router.route(operationError(oldId, 'peer', 'late failure', [path, attempt, 1n]))).resolves.toBeUndefined()
    await expect(router.route(peerCandidate(oldId, path, attempt, 1))).resolves.toBeUndefined()
    await expect(router.route(peerAnswer(oldId, path, attempt, 'late answer'))).resolves.toBeUndefined()
    // Even an unissued operation ID cannot turn a retired sequence into work.
    await expect(router.route(peerCandidate(106n, path, attempt, 2))).resolves.toBeUndefined()
    expect(router.active()).toEqual([current])
    expect(() => router.create(MESSAGE_KIND.peerOffer, peerOfferBody(path, attempt)))
      .toThrow('sequence was reused or regressed')
    const currentAnswer = peerAnswer(currentId, path, identity(105), 'current answer', 2n)
    await router.route(currentAnswer)
    await expect(current.next()).resolves.toEqual(currentAnswer)
  })

  it('keeps unknown, malformed, and current wrong-operation traffic invalid after peer retirement', async () => {
    const router = new OperationRouter(() => undefined)
    const path = identity(111)
    const attempt = identity(112)
    router.create(MESSAGE_KIND.peerOffer, peerOfferBody(path, attempt)).close()
    router.create(MESSAGE_KIND.peerOffer, peerOfferBody(path, identity(115), 2n))
    const unknownId = 116n
    for (const message of [
      peerAnswer(unknownId, path, identity(115), 'current', 2n),
      peerAnswer(unknownId, path, attempt, 'future', 3n),
      peerAnswer(unknownId, identity(117), attempt, 'unknown slot', 1n, 1),
      encodeMessage(MESSAGE_KIND.peerAnswer, unknownId, encodeBody([])),
      operationError(unknownId, 'peer', 'unknown slot', undefined, 1),
      operationError(unknownId, 'peer', 'current wrong operation', [path, identity(115), 2n]),
      operationError(unknownId, 'peer', 'future', [path, attempt, 3n]),
      encodeMessage(MESSAGE_KIND.operationError, unknownId, encodeBody(new Map([[0, 1]]))),
    ]) {
      await expect(router.route(message)).rejects.toMatchObject({ scope: 'session' })
    }
  })

  it('does not hide a live older sequence behind a later retirement watermark', async () => {
    const router = new OperationRouter(() => undefined)
    const path = identity(121)
    const attempt = identity(122)
    const live = router.create(MESSAGE_KIND.peerOffer, peerOfferBody(path, attempt))
    router.create(MESSAGE_KIND.peerOffer, peerOfferBody(path, identity(125), 2n)).close()
    await expect(router.route(peerAnswer(126n, path, attempt, 'wrong operation')))
      .rejects.toMatchObject({ scope: 'session' })
    live.close()
    await expect(router.route(peerAnswer(126n, path, attempt, 'now retired')))
      .resolves.toBeUndefined()
  })

  it('accepts revision authority failures for an active block request', async () => {
    const router = new OperationRouter(() => undefined)

    const operation = router.create(
      MESSAGE_KIND.requestBlocks,
      EMPTY_REQUEST_BODY,
    )
    const operationId = operation.id
    const revisionFailure = operationError(operationId, 'revision', 'lease is no longer valid')

    await expect(router.route(revisionFailure)).resolves.toBeUndefined()
    await expect(operation.next()).resolves.toEqual(revisionFailure)
  })

  it('preserves the exact local cancellation cause across pending and later reads', async () => {
    const router = new OperationRouter(() => undefined)

    const operation = router.create(
      MESSAGE_KIND.listChildren,
      EMPTY_REQUEST_BODY,
    )
    const pending = operation.next()
    const cause = new Error('consumer-owned cancellation')

    operation.cancel(cause)

    await expect(pending).rejects.toBe(cause)
    await expect(operation.next()).rejects.toBe(cause)
  })

  it('rejects authenticated traffic for an operation outside the active or tombstone sets', async () => {
    const router = new OperationRouter(() => undefined)
    const message = encodeMessage(
      MESSAGE_KIND.operationError,
      9n,
      encodeBody(new Map<number, unknown>([
        [0, 1], [1, 4], [2, 0x4006], [3, false], [4, null], [5, 'cancelled'],
      ])),
    )
    await expect(router.route(message)).rejects.toMatchObject({ scope: 'session' })
  })

  it('drops request-compatible traffic after local cancellation but rejects a wrong kind', async () => {
    const router = new OperationRouter(() => undefined)

    const operation = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY)
    const operationId = operation.id
    operation.close()

    const lateProgress = encodeMessage(
      MESSAGE_KIND.scanProgress,
      operationId,
      encodeBody(new Map<number, unknown>([
        [0, 1], [1, identity(11)], [2, 1],
      ])),
    )
    const unrelatedLateControl = encodeMessage(
      MESSAGE_KIND.peerAnswer,
      operationId,
      encodeBody([]),
    )
    const wrongScopedLateError = operationError(operationId, 'block', 'wrong scope')

    await expect(router.route(lateProgress)).resolves.toBeUndefined()
    await expect(router.route(unrelatedLateControl)).rejects.toMatchObject({ scope: 'session' })
    await expect(router.route(wrongScopedLateError)).rejects.toMatchObject({ scope: 'session' })
  })

  it('retains peer binding and continuation fingerprints after local cancellation', async () => {
    const router = new OperationRouter(() => undefined)

    const peerPathId = identity(73)
    const attemptId = identity(74)
    const operation = router.create(
      MESSAGE_KIND.peerOffer,
      peerOfferBody(peerPathId, attemptId),
    )
    const operationId = operation.id
    operation.close()

    const candidate = peerCandidate(operationId, peerPathId, attemptId, 1)
    const answer = peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=late-answer\r\n')
    await expect(router.route(candidate)).resolves.toBeUndefined()
    await expect(router.route(answer)).resolves.toBeUndefined()
    await expect(router.route(answer)).resolves.toBeUndefined()

    const hostile = await Promise.allSettled([
      router.route(peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=conflict\r\n')),
      router.route(peerCandidate(operationId, identity(75), attemptId, 2)),
      router.route(encodeMessage(
        MESSAGE_KIND.catalogResult,
        operationId,
        encodeBody(new Map<number, unknown>([[0, 1], [1, identity(76)]])),
      )),
      router.route(operationError(operationId, 'directory', 'wrong scope')),
    ])
    expect(hostile.map((result) => result.status)).toEqual([
      'rejected',
      'rejected',
      'rejected',
      'rejected',
    ])
    for (const result of hostile) {
      expect(result).toMatchObject({ status: 'rejected', reason: { scope: 'session' } })
    }
  })

  it('shares peer continuation authority with the tombstone across a remote-final race', async () => {
    const router = new OperationRouter(() => undefined)

    const peerPathId = identity(78)
    const attemptId = identity(79)
    const operation = router.create(
      MESSAGE_KIND.peerOffer,
      peerOfferBody(peerPathId, attemptId),
    )
    const operationId = operation.id
    const final = operationError(operationId, 'peer', 'negotiation failed', [peerPathId, attemptId, 1n])
    const candidate = peerCandidate(operationId, peerPathId, attemptId, 1)

    const capturedRace = await Promise.allSettled([
      router.route(final),
      router.route(candidate),
      router.route(candidate),
    ])
    expect(capturedRace.map((result) => result.status)).toEqual([
      'fulfilled',
      'fulfilled',
      'fulfilled',
    ])
    await expect(operation.next()).resolves.toEqual(final)
    await expect(router.route(candidate)).resolves.toBeUndefined()
    await expect(router.route(final)).resolves.toBeUndefined()

    const answer = peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=late-answer\r\n')
    await expect(router.route(answer)).resolves.toBeUndefined()
    await expect(router.route(answer)).resolves.toBeUndefined()
    await expect(router.route(
      peerAnswer(operationId, peerPathId, attemptId, 'v=0\r\ns=conflict\r\n'),
    )).rejects.toMatchObject({ scope: 'session' })
    await expect(router.route(
      peerCandidate(operationId, peerPathId, identity(80), 2),
    )).rejects.toMatchObject({ scope: 'session' })
    await expect(router.route(
      operationError(operationId, 'peer', 'different final', [peerPathId, attemptId, 1n]),
    )).rejects.toMatchObject({ scope: 'session' })
  })

  it('rejects nonterminal traffic introduced after a remote final', async () => {
    const router = new OperationRouter(() => undefined)

    const operation = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY)
    const operationId = operation.id
    const final = encodeMessage(
      MESSAGE_KIND.catalogResult,
      operationId,
      encodeBody(new Map<number, unknown>([[0, 1], [1, identity(14)]])),
    )
    await router.route(final)
    await expect(operation.next()).resolves.toEqual(final)

    const lateProgress = encodeMessage(
      MESSAGE_KIND.scanProgress,
      operationId,
      encodeBody(new Map<number, unknown>([
        [0, 1], [1, identity(15)], [2, 1],
      ])),
    )
    await expect(router.route(lateProgress)).rejects.toMatchObject({ scope: 'session' })
  })

  it('enforces and releases the protocol-session control backlog', async () => {
    const router = new OperationRouter(() => undefined)

    const operation = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY)
    const operationId = operation.id
    const progress = encodeMessage(
      MESSAGE_KIND.scanProgress,
      operationId,
      encodeBody(new Map<number, unknown>([
        [0, 1], [1, identity(17)], [2, 1],
      ])),
    )
    for (let index = 0; index < SESSION_CONTROL_BACKLOG; index += 1) {
      await router.route(progress)
    }
    await expect(router.route(progress)).rejects.toMatchObject({ scope: 'session' })

    await expect(operation.next()).resolves.toEqual(progress)
    await expect(router.route(progress)).resolves.toBeUndefined()
  })

  it('retains only the authenticated sender stop code as share-wide evidence', async () => {
    for (const code of [0x1001, 0x1008]) {
      const router = new OperationRouter(() => undefined)
      await router.route(encodeMessage(
        MESSAGE_KIND.sessionTerminal,
        undefined,
        encodeBody(new Map<number, unknown>([[0, 1], [1, code], [2, 'same message']])),
      ))
      expect(router.senderStop instanceof SenderStoppedError).toBe(code === 0x1008)
    }
  })

  it('drops authenticated frames after the first session terminal', async () => {
    const router = new OperationRouter(() => undefined)
    await router.route(encodeMessage(
      MESSAGE_KIND.sessionTerminal,
      undefined,
      encodeBody(new Map<number, unknown>([[0, 1], [1, 0x1001], [2, 'done']])),
    ))
    const late = encodeMessage(
      MESSAGE_KIND.openResults,
      18n,
      encodeBody(new Map<number, unknown>([[0, 1], [1, []]])),
    )
    await expect(router.route(late)).resolves.toBeUndefined()
  })

  it('discards remotely-finalized buffers when the session terminates', async () => {
    const router = new OperationRouter(() => undefined)

    const operation = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY)
    const operationId = operation.id
    await router.route(encodeMessage(
      MESSAGE_KIND.scanProgress,
      operationId,
      encodeBody(new Map<number, unknown>([
        [0, 1], [1, identity(20)], [2, 1],
      ])),
    ))
    await router.route(encodeMessage(
      MESSAGE_KIND.catalogResult,
      operationId,
      encodeBody(new Map<number, unknown>([[0, 1], [1, identity(21)]])),
    ))

    const terminal = encodeMessage(
      MESSAGE_KIND.sessionTerminal,
      undefined,
      encodeBody(new Map<number, unknown>([[0, 1], [1, 0x1001], [2, 'done']])),
    )
    await router.route(terminal)
    await expect(operation.next()).rejects.toMatchObject({ scope: 'session' })
  })

  it('bounds active operations independently of the tombstone budget', () => {
    const router = new OperationRouter(() => undefined)
    for (let index = 0; index < MAXIMUM_ACTIVE_OPERATIONS; index += 1) {
      router.create(MESSAGE_KIND.openRevisions, EMPTY_REQUEST_BODY)
    }

    expect(() => router.create(
      MESSAGE_KIND.openRevisions,
      EMPTY_REQUEST_BODY,
    )).toThrow(
      /Active operation budget is exhausted/,
    )
  })

  it('rejects active operations with OperationRetryError without ending the session and ignores retired retries', async () => {
    let terminated = false
    const router = new OperationRouter(() => { terminated = true })
    const retryBody = encodeBody(new Map<number, unknown>([[0, 1], [1, OPERATION_RETRY_REASON.replayWindow]]))
    expect(() => validateSenderControlBody(MESSAGE_KIND.operationRetry, retryBody)).not.toThrow()
    expect(() => validateSenderControlBody(
      MESSAGE_KIND.operationRetry,
      encodeBody(new Map<number, unknown>([[0, 1], [1, 99]])),
    )).toThrow()

    // Waiting reader path.
    const active = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY)
    const waiting = active.next()
    await router.route(encodeMessage(MESSAGE_KIND.operationRetry, active.id, retryBody))
    await expect(waiting).rejects.toBeInstanceOf(OperationRetryError)
    expect(router.owns(active)).toBe(false)
    expect(terminated).toBe(false)

    // Buffered message path (retry arrives before next() is called).
    const buffered = router.create(MESSAGE_KIND.openRevisions, EMPTY_REQUEST_BODY)
    await router.route(encodeMessage(MESSAGE_KIND.operationRetry, buffered.id, retryBody))
    await expect(buffered.next()).rejects.toBeInstanceOf(OperationRetryError)

    // Tombstoned (remote-final) operation safely drops a late operationRetry.
    const completed = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY)
    await router.route(encodeMessage(
      MESSAGE_KIND.catalogResult,
      completed.id,
      encodeBody(new Map<number, unknown>([[0, 1], [1, identity(99)]])),
    ))
    await expect(router.route(encodeMessage(MESSAGE_KIND.operationRetry, completed.id, retryBody))).resolves.toBeUndefined()

    // Evicted tombstone (id <= lastIssuedId) safely drops operationRetry; unknown future ID still fails closed.
    const evictedId = completed.id
    for (let index = 0; index < MAXIMUM_RECENT_TOMBSTONES + 2; index += 1) {
      const filler = router.create(MESSAGE_KIND.listChildren, EMPTY_REQUEST_BODY)
      filler.close()
    }
    await expect(router.route(encodeMessage(MESSAGE_KIND.operationRetry, evictedId, retryBody))).resolves.toBeUndefined()
    await expect(router.route(encodeMessage(MESSAGE_KIND.operationRetry, 999_999n, retryBody)))
      .rejects.toMatchObject({ scope: 'session' })
    expect(terminated).toBe(false)
  })
})

function peerAnswer(
  operationId: bigint,
  peerPathId: Uint8Array<ArrayBuffer>,
  attemptId: Uint8Array<ArrayBuffer>,
  sdp: string,
  sequence = 1n,
  peerSlot = 0,
) {
  return encodeMessage(
    MESSAGE_KIND.peerAnswer,
    operationId,
    encodeBody([5, peerPathId, attemptId, sequence, peerSlot, 0, sdp]),
  )
}

function peerOfferBody(
  peerPathId: Uint8Array<ArrayBuffer>,
  attemptId: Uint8Array<ArrayBuffer>,
  sequence = 1n,
): Uint8Array<ArrayBuffer> {
  return encodeBody([5, peerPathId, attemptId, sequence, 0, 0, 'v=0\r\ns=offer\r\n', null])
}

function peerCandidate(
  operationId: bigint,
  peerPathId: Uint8Array<ArrayBuffer>,
  attemptId: Uint8Array<ArrayBuffer>,
  seed: number,
) {
  return encodeMessage(
    MESSAGE_KIND.peerCandidate,
    operationId,
    encodeBody([
      5,
      peerPathId,
      attemptId,
      1n,
      0,
      0,
      `candidate:${seed} 1 udp 1 192.0.2.${seed} ${5_000 + seed} typ host`,
      'data',
      0,
      'windshare',
    ]),
  )
}

function scanProgress(
  operationId: bigint,
  attemptId: Uint8Array<ArrayBuffer>,
) {
  return encodeMessage(
    MESSAGE_KIND.scanProgress,
    operationId,
    encodeBody(new Map<number, unknown>([
      [0, 1], [1, attemptId], [2, 1],
    ])),
  )
}

function operationError(
  operationId: bigint,
  scope: 'block' | 'directory' | 'peer' | 'revision',
  message: string,
  binding?: readonly [Uint8Array<ArrayBuffer>, Uint8Array<ArrayBuffer>, bigint],
  peerSlot = 0,
) {
  const [scopeId, code] = operationErrorRegistry(scope)
  return encodeMessage(
    MESSAGE_KIND.operationError,
    operationId,
    encodeBody(new Map<number, unknown>([
      [0, scope === 'peer' ? 3 : 1], [1, scopeId], [2, code], [3, false], [4, null], [5, message],
      ...(scope === 'peer' ? [[6, [...(binding ?? [identity(201), identity(202), 1n]), peerSlot]]] as [number, unknown][] : []),
    ])),
  )
}

function operationErrorRegistry(
  scope: 'block' | 'directory' | 'peer' | 'revision',
): readonly [number, number] {
  switch (scope) {
    case 'directory':
      return [2, 0x2001]
    case 'revision':
      return [3, 0x3008]
    case 'block':
      return [4, 0x4001]
    case 'peer':
      return [5, 0x5001]
  }
}
