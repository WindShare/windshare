import type { Suite02CapabilityKey, Suite02CapabilityLink } from '../../crypto/suite02-link'
import type { RelayCandidates } from '../../receiver/relay-selection/candidates'
import { deriveRecoveryScope, type RecoveryScope } from '../../transfer/recovery-scope'
import type { BuiltinNetwork } from '../network/builtin'

export type ReceiverNetwork = Pick<BuiltinNetwork, 'resolve' | 'iceEndpoints'> & Partial<Pick<BuiltinNetwork, 'verifiedAliases'>>

/** A checkpoint always records the original hints. Only a unanimous stop can
 * use late bindings, and only for endpoints in this link's completed race. */
export class LinkRecovery {
  readonly original: Promise<RecoveryScope | undefined>
  readonly #candidates: RelayCandidates
  readonly #network: ReceiverNetwork
  readonly #hasAliases: boolean
  #confirmed: RecoveryScope | undefined

  constructor(hints: Suite02CapabilityLink, candidates: RelayCandidates, network: ReceiverNetwork) {
    this.original = deriveRecoveryScope(hints).catch(() => undefined)
    this.#candidates = candidates
    this.#network = network
    this.#hasAliases = hints.nodeAliases.length > 0
  }

  get confirmed(): RecoveryScope | undefined { return this.#confirmed }

  readonly confirmRelays = async (key: Suite02CapabilityKey): Promise<void> => {
    this.#confirmed = undefined
    if (!this.#candidates.complete) return
    const relays = this.#candidates.bases
    const nodeAliases = this.#network.verifiedAliases?.(relays) ?? []
    if (!this.#hasAliases && nodeAliases.length === 0) return
    const [original, resolved] = await Promise.all([
      this.original, deriveRecoveryScope({ ...key, relays, nodeAliases }),
    ])
    if (!original || resolved.share !== original.share) return
    const candidates = [...new Set([...original.candidates, ...resolved.candidates])].sort()
    this.#confirmed = Object.freeze({ share: original.share, candidates: Object.freeze(candidates) })
  }
}
