import { message, MessageError, type Message } from './locale'
import { sharedCopy } from './locales'

const requestFailed = message(sharedCopy, 'requestFailed')
const DEFAULT_REQUEST_TIMEOUT_MS = 15_000

type Fault = Readonly<Record<string, unknown>>

export class RequestError extends MessageError {
  constructor(readonly status: number, readonly code: string, description: Message, readonly fault: Fault) {
    super(description)
  }
}

export type FaultMessage = Message | ((fault: Fault) => Message)

export interface RequestOptions extends RequestInit {
  data?: unknown
  timeoutMs?: number
  messages?: Readonly<Record<string, FaultMessage>>
}

function resolveFaultMessage(
  messages: Readonly<Record<string, FaultMessage>> | undefined,
  code: string,
  fault: Fault,
): Message {
  if (!messages || !Object.hasOwn(messages, code)) {
    return code === 'json_required' ? message(sharedCopy, 'invalidContentType') : requestFailed
  }
  const entry = messages[code]
  return typeof entry === 'function' ? entry(fault) : entry
}

export async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const { data, messages, timeoutMs = DEFAULT_REQUEST_TIMEOUT_MS, signal, headers, ...init } = options
  const timeout = AbortSignal.timeout(timeoutMs)
  const response = await fetch(path, {
    credentials: 'same-origin',
    ...init,
    method: init.method ?? (data === undefined ? 'GET' : 'POST'),
    headers: { ...(data === undefined ? {} : { 'Content-Type': 'application/json' }), ...headers },
    body: data === undefined ? undefined : JSON.stringify(data),
    signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
  })
  if (!response.ok) {
    const body = await response.json().catch(() => null)
    const fault: Fault = body && typeof body === 'object' ? body : {}
    const reason = fault.error ?? fault.reason ?? fault.kind
    const code = typeof reason === 'string' ? reason : ''
    throw new RequestError(response.status, code, resolveFaultMessage(messages, code, fault), fault)
  }
  return response.json() as Promise<T>
}

export function messageOf(error: unknown): Message {
  if (error instanceof MessageError) return error.userMessage
  if (error instanceof TypeError || (error instanceof DOMException && error.name === 'TimeoutError')) {
    return message(sharedCopy, 'unreachable')
  }
  return requestFailed
}
