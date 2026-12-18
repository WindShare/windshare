import type { CatalogScanProgress } from '../../catalog/client'
import type { ReceiverConnectionSnapshot } from '../../receiver/connection-state'
import { EMPTY_RECEIVER_PATH_ACTIVITY, type ReceiverPathActivitySnapshot } from '../../receiver/path-activity'
import type { JoinedBrowserShare } from './gateway'

export interface JoinedConnectionSnapshot {
  readonly joinSessionId: number
  readonly publicShareId: string
  readonly connection: ReceiverConnectionSnapshot
  readonly pathActivity: ReceiverPathActivitySnapshot
}

interface JoinedShareObservationOptions {
  readonly onConnection: (snapshot: JoinedConnectionSnapshot) => void
  readonly onCatalogScanProgress: (joined: JoinedBrowserShare, progress: CatalogScanProgress) => void
  readonly onProtocolGeneration: (joined: JoinedBrowserShare) => void
}

/** Foreground observations drive presentation and admission. Stop delivery follows the session. */
export class JoinedShareObservation {
  readonly #options: JoinedShareObservationOptions
  #subscriptions: Array<() => void> | undefined

  constructor(options: JoinedShareObservationOptions) {
    this.#options = options
  }

  observe(joined: JoinedBrowserShare, joinSessionId: number): void {
    this.close()
    const subscriptions: Array<() => void> = []
    const { publicShareId } = joined
    let connection: ReceiverConnectionSnapshot | undefined
    let pathActivity = EMPTY_RECEIVER_PATH_ACTIVITY
    const publish = () => {
      if (this.#subscriptions !== subscriptions || !connection) return
      this.#options.onConnection(Object.freeze({ joinSessionId, publicShareId, connection, pathActivity }))
    }

    // Both sources replay synchronously. Publish their combined state only after all
    // listeners can be detached, including if the first notification starts another join.
    try {
      subscriptions.push(joined.subscribeConnection(next => { connection = next; publish() }))
      subscriptions.push(joined.subscribePathActivity(next => { pathActivity = next; publish() }))
      subscriptions.push(joined.subscribeCatalogScanProgress(progress => {
        if (this.#subscriptions === subscriptions) this.#options.onCatalogScanProgress(joined, progress)
      }))
      subscriptions.push(joined.subscribeProtocolGeneration(() => {
        if (this.#subscriptions === subscriptions) this.#options.onProtocolGeneration(joined)
      }))
    } catch (error) {
      for (const unsubscribe of subscriptions) unsubscribe()
      throw error
    }
    this.#subscriptions = subscriptions
    publish()
  }

  close(): void {
    const subscriptions = this.#subscriptions
    this.#subscriptions = undefined
    if (subscriptions) for (const unsubscribe of subscriptions) unsubscribe()
  }
}
