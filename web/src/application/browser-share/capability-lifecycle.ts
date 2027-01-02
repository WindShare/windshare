import { concatBytes, encodeBase64Url } from '../../crypto/bytes'
import { cloneSuite02Capability, type Suite02CapabilityLink } from '../../crypto/suite02-link'
import { capabilityFingerprint, capabilityFromInput } from './capability-input'
import {
  capabilityRedactionValuesFromInput,
  createCapabilityRedactor,
  type CapabilityRedactor,
} from '../../security/capability-redactor'
import { formatDiagnosticValue } from '../../security/diagnostic-formatter'
import { VisitCopies } from '../receive/visit-copies'

export type DiagnosticFormatter = (
  error: unknown,
  redactor: CapabilityRedactor | undefined,
) => string

export interface CapabilityLifecycleOptions {
  readonly diagnosticFormatter?: DiagnosticFormatter
}

type Authority =
  | { kind: 'parsing' }
  | { kind: 'ready'; capability: Suite02CapabilityLink }
  | { kind: 'invalid'; error: unknown }
  | { kind: 'released' }

type AccessSource =
  | { kind: 'link'; parsed: Promise<Suite02CapabilityLink> }
  | { kind: 'pickup'; capability: Suite02CapabilityLink }

/** The fingerprint and every JOIN share a single parse, including its failure. */
export class ShareAccess {
  readonly pickup: VisitCopies | undefined
  readonly fingerprint: Promise<string | undefined>
  readonly redactor: CapabilityRedactor
  readonly #parsed: Promise<void>
  #authority: Authority

  private constructor(redactor: CapabilityRedactor, source: AccessSource) {
    this.redactor = redactor
    if (source.kind === 'link') {
      this.#authority = { kind: 'parsing' }
      this.#parsed = source.parsed.then(capability => {
        if (this.#authority.kind === 'released') capability.readSecret.fill(0)
        else this.#authority = { kind: 'ready', capability }
      }, (error: unknown) => {
        if (this.#authority.kind !== 'released') this.#authority = { kind: 'invalid', error }
      })
      this.fingerprint = this.#parsed.then(() =>
        this.#authority.kind === 'ready' ? capabilityFingerprint(this.#authority.capability) : undefined)
    } else {
      this.pickup = new VisitCopies()
      this.#authority = { kind: 'ready', capability: source.capability }
      this.#parsed = Promise.resolve()
      this.fingerprint = capabilityFingerprint(source.capability)
    }
  }

  static fromInput(input: string, pageUrl: string): ShareAccess {
    const redactor = createCapabilityRedactor(capabilityRedactionValuesFromInput(input, pageUrl))
    return new ShareAccess(redactor, { kind: 'link', parsed: capabilityFromInput(input, pageUrl) })
  }

  /** Takes ownership of a verified delivery without turning it into a navigation. */
  static adopt(capability: Suite02CapabilityLink): ShareAccess {
    const key = concatBytes([Uint8Array.of(capability.suite), capability.readSecret, capability.pkHash])
    try {
      return new ShareAccess(createCapabilityRedactor({
        fragment: encodeBase64Url(key),
        separateKey: encodeBase64Url(capability.readSecret),
      }), { kind: 'pickup', capability })
    } finally {
      key.fill(0)
    }
  }

  get canRetry(): boolean { return this.#authority.kind === 'ready' }

  readonly copyForJoin = async (): Promise<Suite02CapabilityLink> => {
    await this.#parsed
    const authority = this.#authority
    if (authority.kind === 'invalid') throw authority.error
    if (authority.kind !== 'ready') throw new Error('Share access has ended')
    return cloneSuite02Capability(authority.capability)
  }

  releaseAuthority(): void {
    if (this.#authority.kind === 'ready') this.#authority.capability.readSecret.fill(0)
    this.#authority = { kind: 'released' }
  }

  release(): void {
    this.releaseAuthority()
    this.redactor.clear()
  }
}

/** A replacement can roll back. Keep the committed share's redactor until its session is retired. */
export class CapabilityLifecycle {
  readonly #diagnosticFormatter: DiagnosticFormatter
  #committed: ShareAccess | undefined
  #candidate: { phase: 'joining' | 'retry'; access: ShareAccess } | undefined

  constructor(options: CapabilityLifecycleOptions = {}) {
    this.#diagnosticFormatter = options.diagnosticFormatter ?? formatPublicError
  }

  get committedIdentity(): Promise<string | undefined> | undefined {
    return this.#committed?.fingerprint
  }

  get pickup(): VisitCopies | undefined {
    // A retryable replacement may coexist with a restored workspace. Only the
    // committed visit can own downloads until the next JOIN actually succeeds.
    return (this.#committed ?? this.#candidate?.access)?.pickup
  }

  get retryable(): ShareAccess | undefined {
    return this.#candidate?.phase === 'retry' ? this.#candidate.access : undefined
  }

  stage(access: ShareAccess): void {
    if (this.#candidate?.access !== access) this.discard()
    this.#candidate = { phase: 'joining', access }
  }

  owns(access: ShareAccess): boolean {
    return this.#candidate?.access === access || this.#committed === access
  }

  fail(access: ShareAccess, disposition: 'retry' | 'discard'): void {
    if (this.#candidate?.access !== access) return
    if (disposition === 'retry' && access.canRetry) this.#candidate.phase = 'retry'
    else this.discard()
  }

  commit(access: ShareAccess): void {
    if (this.#candidate?.access !== access) throw new Error('Share access is no longer current')
    // BrowserSessionFactory already owns the reconnect key.
    access.releaseAuthority()
    this.#committed?.release()
    this.#committed = access
    this.#candidate = undefined
  }

  discard(): void {
    this.#candidate?.access.release()
    this.#candidate = undefined
  }

  clear(): void {
    this.discard()
    this.#committed?.release()
    this.#committed = undefined
  }

  publicError(error: unknown, access = this.#committed): string {
    const redactor = access?.redactor
    const formatted = this.#diagnosticFormatter(error, redactor)
    return redactor?.redactText(formatted) ?? formatted
  }
}

export function formatPublicError(
  error: unknown,
  redactor: CapabilityRedactor | undefined,
): string {
  const detached = formatDiagnosticValue(
    error,
    redactor === undefined ? {} : { redactText: redactor.redactText },
  )
  const message = diagnosticMessageFromDetached(detached) ??
    'An unexpected receiver error occurred.'
  return redactor?.redactText(message) ?? message
}

function diagnosticMessageFromDetached(value: unknown): string | undefined {
  if (typeof value === 'string' && value.length > 0) return value
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return undefined
  if ('message' in value && typeof value.message === 'string' && value.message.length > 0) {
    return value.message
  }
  if ('cause' in value) return diagnosticMessageFromDetached(value.cause)
  if ('errors' in value && Array.isArray(value.errors)) {
    for (const nested of value.errors) {
      const message = diagnosticMessageFromDetached(nested)
      if (message !== undefined) return message
    }
  }
  return undefined
}
