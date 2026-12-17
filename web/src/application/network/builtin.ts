import release from '../../../../deploy/network/release.json'
import { NetworkDirectory, type DirectoryObservation, type NetworkDirectoryOptions } from '../../network/directory'
import { defaultICEEndpointPool, directoryICEEndpointPool } from '../../connectivity/ice-policy/defaults'
import type { ICEEndpointSource } from '../../connectivity/ice-policy/endpoints'
import type { NetworkRoot } from '../../network/contracts/node-directory'
import type { Suite02CapabilityLink } from '../../crypto/suite02-link'
import { resolveLinkRelays } from './resolve'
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
  #source(): NetworkDirectory {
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
    return this.#directory
  }
  iceEndpoints(): ICEEndpointSource {
    if (this.#release.roots.length === 0) return defaultICEEndpointPool()
    const source = this.#source()
    return {
      prepare: () => {
        // Wait only for local verification. Mirrors update later attempts independently.
        source.startUpdates()
        return source.ready
      },
      current: () => directoryICEEndpointPool(source.snapshot),
    }
  }
  resolve(capability: Suite02CapabilityLink): RelayCandidates {
    const source = capability.nodeAliases.length > 0 ? this.#source() : undefined
    return resolveLinkRelays(capability, source)
  }
  close(): void {
    this.#directory?.close()
  }
}
