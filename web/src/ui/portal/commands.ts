export type KeySubmissionOutcome =
  | 'accepted'
  | 'invalid'
  | 'failed'
  | 'requires-full-link'
  | 'ignored'

/** The homepage submits intent without owning a receiver or its storage. */
export interface PortalCommands {
  submitKey(input: string): KeySubmissionOutcome | Promise<KeySubmissionOutcome>
}
