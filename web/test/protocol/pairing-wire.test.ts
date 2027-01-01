import { describe, expect, it } from 'vitest'

import { PairingCode } from '../../src/pairing/code'
import {
  encodeJoinCommand, MAX_JOIN_EVENT, parseJoinEvent,
  type AttemptID, type JoinCommand, type JoinEvent,
} from '../../src/pairing/wire'
import { loadVectorFile } from '../vectors'

const vectors = loadVectorFile(new URL('../../../core/testvectors/pairing-wire.json', import.meta.url))
const slot = new PairingCode('042 193 605').slot()
const attempt = new Uint8Array(16).fill(0xcd) as AttemptID
const point = new Uint8Array(32).fill(0x11)
const tag = new Uint8Array(32).fill(0x22)
const request = Uint8Array.of(0, 0, 0, 7, ...tag)

const commands: Record<string, JoinCommand> = {
  join: { kind: 'join', slot, point },
  rejoin: { kind: 'rejoin', slot, attempt },
  prove: { kind: 'prove', proof: tag },
  recover: { kind: 'recover', request },
  acknowledge: { kind: 'acknowledge', receipt: tag },
}
const events: Record<string, JoinEvent> = {
  answered: { kind: 'answered', attempt, point },
  delivered: { kind: 'delivered', payload: new Uint8Array(80).fill(0x33) },
  recoveryProof: { kind: 'recoveryProof', proof: tag },
  unavailable: { kind: 'refused', reason: 'unavailable' },
  busy: { kind: 'refused', reason: 'busy' },
  rateLimited: { kind: 'refused', reason: 'rateLimited' },
}

describe('pairing /join frames', () => {
  it.each(vectors.cases)('$name', ({ name, direction, hex, valid }) => {
    const data = Uint8Array.from(Buffer.from(String(hex), 'hex'))
    if (direction === 'fromJoin' && valid) {
      expect(encodeJoinCommand(commands[name]!)).toEqual(data)
    }
    if (direction !== 'toJoin' || !valid) {
      expect(() => parseJoinEvent(data)).toThrow(TypeError)
      return
    }
    const event = parseJoinEvent(data)
    data.fill(0)
    expect(event).toEqual(events[name])
  })

  it('checks the complete message budget before copying', () => {
    const data = new Uint8Array(MAX_JOIN_EVENT + 1)
    data.set([1, 0xc2])
    expect(() => parseJoinEvent(data)).toThrow(TypeError)
    expect(parseJoinEvent(data.subarray(0, MAX_JOIN_EVENT)).kind).toBe('delivered')
    expect(() => parseJoinEvent(data.subarray(0, 1))).toThrow(TypeError)
  })

  it('refuses malformed inputs even across untyped worker boundaries', () => {
    const invalid = [
      { kind: 'join', slot: '042193605', point },
      { kind: 'join', slot, point: point.subarray(1) },
      { kind: 'rejoin', slot, attempt: new Uint8Array(16) },
      { kind: 'prove', proof: tag.subarray(1) },
      { kind: 'recover', request: new Uint8Array(request.length) },
      { kind: 'acknowledge', receipt: request },
    ]
    for (const command of invalid) {
      expect(() => encodeJoinCommand(command as JoinCommand)).toThrow(TypeError)
    }
  })
})
