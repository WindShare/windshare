/**
 * Base error for remote wire or domain protocol contract violations (canonical
 * encoding, schema constraints, and authenticated protocol invariants).
 * Distinguishes peer protocol violations from local storage, resource-budget,
 * or caller-programming faults without coupling session/recovery to domain
 * modules.
 */
export class ProtocolViolationError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'ProtocolViolationError'
  }
}
