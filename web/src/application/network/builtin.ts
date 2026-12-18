import release from '../../../../deploy/network/release.json'
import { NetworkDirectory, type DirectoryObservation, type NetworkDirectoryOptions } from '../../network/directory'
import { defaultICEEndpointPool, directoryICEEndpointPool } from '../../connectivity/ice-policy/defaults'
import type { ICEEndpointSource } from '../../connectivity/ice-policy/endpoints'
import type { NetworkRoot } from '../../network/contracts/node-directory'
import type { Suite02CapabilityLink } from '../../crypto/suite02-link'
import { resolveLinkRelays } from './resolve'
import { canonicalRelayIdentity } from '../../network/contracts/relay-endpoint'
import type { RelayCandidates } from '../../receiver/relay-selection/candidates'

export interface BuiltinNetworkRelease {
  readonly network: string
  readonly roots: readonly NetworkRoot[]
  readonly mirrors: readonly string[]
  readonly snapshot: unknown
}

export interface BuiltinNetworkDependencies {
  readonly release?: BuiltinNetworkRelease
  readonly directory?: Pick<NetworkDirectoryOptions, 'cache' | 'fetch' | 'now' | 'origin'>
}

export class BuiltinNetwork {
  readonly #release: BuiltinNetworkRelease
  readonly #directoryOptions: BuiltinNetworkDependencies['directory']
  #directory: NetworkDirectory | undefined
  readonly #observe: ((event: DirectoryObservation) => void) | undefined
  constructor(
    observe?: (event: DirectoryObservation) => void,
    dependencies: BuiltinNetworkDependencies = {},
  ) {
    this.#observe = observe
    this.#release = dependencies.release ?? (release as BuiltinNetworkRelease)
    this.#directoryOptions = dependencies.directory
  }
  #liveDirectory(): NetworkDirectory {
    const origin = this.#directoryOptions?.origin ?? (typeof location === 'undefined' ? undefined : location.origin)
    this.#directory ??= new NetworkDirectory({
      network: this.#release.network,
      roots: this.#release.roots,
      // Native release-asset fallbacks (e.g. GitHub Releases) lack CORS headers
      // and cannot be fetched by browsers; wire only live CORS-enabled mirrors.
      mirrors: this.#release.mirrors,
      ...(this.#release.snapshot === null || this.#release.snapshot === undefined ? {} : { embedded: JSON.stringify(this.#release.snapshot) }),
      ...(this.#observe === undefined ? {} : { observe: this.#observe }),
      ...(origin === undefined ? {} : { origin }),
      ...(this.#directoryOptions?.cache === undefined ? {} : { cache: this.#directoryOptions.cache }),
      ...(this.#directoryOptions?.fetch === undefined ? {} : { fetch: this.#directoryOptions.fetch }),
      ...(this.#directoryOptions?.now === undefined ? {} : { now: this.#directoryOptions.now }),
    })
    // Alias resolution and ICE share a single refresh that can finish during the relay handshake.
    this.#directory.startUpdates()
    return this.#directory
  }
  iceEndpoints(): ICEEndpointSource {
    if (this.#release.roots.length === 0) return defaultICEEndpointPool()
    const source = this.#liveDirectory()
    return {
      localVerification: source.localVerification,
      current: () => directoryICEEndpointPool(source.snapshot),
    }
  }
  resolve(capability: Suite02CapabilityLink): RelayCandidates {
    const source = capability.nodeAliases.length > 0 ? this.#liveDirectory() : undefined
    return resolveLinkRelays(capability, source)
  }
  verifiedAliases(endpoints: readonly string[]): readonly string[] {
    // Reading existing trust must not start a directory update for a URL-only link.
    const snapshot = this.#directory?.snapshot
    if (!snapshot) return []
    const identities = new Set(endpoints.map(canonicalRelayIdentity))
    return snapshot.nodes.filter(node => identities.has(node.identity)).map(node => node.alias)
  }
  close(): void {
    this.#directory?.close()
  }
}
