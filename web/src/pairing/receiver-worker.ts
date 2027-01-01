import { deriveScalar } from './password'
import type { ReceiverReply, ReceiverRequest } from './receiver'
import type { Pending } from './spake2/confirmation'
import { startExchange, type Receiver } from './spake2/exchange'

type State =
  | { kind: 'password' }
  | { kind: 'pB', receiver: Receiver }
  | { kind: 'cB', pending: Pending }

let state: State | undefined = { kind: 'password' }

function send(reply: ReceiverReply) {
  globalThis.postMessage(reply, { transfer: [reply.bytes.buffer] })
}

async function advance(current: State, request: ReceiverRequest) {
  if (current.kind === 'password' && request.kind === 'password') {
    const { bytes: password, salt, aad } = request
    const w = await deriveScalar(password, salt)
    password.fill(0)
    const { pA, receiver } = await startExchange(w, aad)
    state = { kind: 'pB', receiver }
    send({ kind: 'pA', bytes: pA })
  } else if (current.kind === 'pB' && request.kind === 'pB') {
    const { cA, pending } = await current.receiver.initiate(request.bytes)
    state = { kind: 'cB', pending }
    send({ kind: 'cA', bytes: cA })
  } else if (current.kind === 'cB' && request.kind === 'cB') {
    const key = await current.pending.confirm(request.bytes)
    const bytes = key.takeBytes()
    try {
      send({ kind: 'key', bytes })
    } finally {
      if (bytes.byteLength) bytes.fill(0)
    }
  } else {
    throw new Error('Unexpected pairing step')
  }
}

globalThis.onmessage = async ({ data }: MessageEvent<ReceiverRequest>) => {
  // Consume before yielding to WebCrypto. Only the worker for this attempt
  // can own the successor, and the caller terminates it on every exit.
  const current = state
  state = undefined
  try {
    if (!current) throw new Error('Pairing step already consumed')
    await advance(current, data)
  } catch {
    // Library diagnostics and credential material must stay inside the worker.
    globalThis.postMessage(null)
  } finally {
    if (data.kind === 'password') data.bytes.fill(0)
  }
}
