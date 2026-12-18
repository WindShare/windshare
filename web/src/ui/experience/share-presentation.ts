import { pausedJoinTitle } from '../connection/initial-join-presentation'
import { receiverCopy } from '../locales/receiver'
import type { InitialJoinState } from '../../receiver/initial-join'
import type { ReceiverSnapshot, ReplacementStatus } from '../model'
import type { TaskBlocking } from '../tasks'

export function downloadScopeLabel(share: ReceiverSnapshot['share'], draft: ReceiverSnapshot['draft'], t = receiverCopy.en.saving): string {
  if (share !== null && share.kind !== 'browser') return share.kind === 'file' ? t.downloadFile : t.downloadOriginal
  if (draft.scope === 'selected') return t.downloadSelected
  return draft.scope === 'current-folder' ? t.downloadFolder : t.downloadAll
}

export function shareConnectionLabel(connection: ReceiverSnapshot['connection'], phase: ReceiverSnapshot['phase'], t = receiverCopy.en.connection): string {
  switch (connection.kind) {
    case 'connected': return t.senderConnected
    case 'reconnecting': return connection.activity.kind === 'waiting' ? t.waitingReconnect : t.reconnecting
    case 'ended': return t.shareEnded
    case 'unavailable': return connection.reason === 'access-denied' ? t.relayAccessDenied : t.unavailable
    case 'idle': {
      const join = connection.join
      if (join !== undefined) return initialJoinLabel(join, t)
      return phase === 'joining' ? t.connectingSender : ''
    }
  }
}

function initialJoinLabel(join: InitialJoinState, t: typeof receiverCopy.en.connection): string {
  switch (join.kind) {
    case 'paused':
      return pausedJoinTitle(join.reason, t)
    case 'waiting':
      if (join.reason === 'server') return t.relayUnavailable
      if (join.reason === 'bandwidth') return t.waitingBandwidth
      return join.mode === 'continuous' ? t.waitingSender : t.connectingSender
    case 'connecting':
      if (join.congestion === 'bandwidth') return t.waitingBandwidth
      return join.mode === 'continuous' ? t.waitingSender : t.connectingSender
  }
}

const RECONNECTING: TaskBlocking = Object.freeze({ kind: 'reconnecting' })
const RELAY_BANDWIDTH: TaskBlocking = Object.freeze({ kind: 'relay-bandwidth' })
const SHARE_ENDED: TaskBlocking = Object.freeze({ kind: 'share-ended' })
const ACCESS_DENIED: TaskBlocking = Object.freeze({ kind: 'access-denied' })
const UNAVAILABLE: TaskBlocking = Object.freeze({ kind: 'unavailable' })

export function taskConnectionBlocking(connection: ReceiverSnapshot['connection']): TaskBlocking | null {
  if (connection.kind === 'reconnecting') {
    return connection.activity.kind === 'waiting' && connection.activity.reason === 'bandwidth'
      ? RELAY_BANDWIDTH : RECONNECTING
  }
  if (connection.kind === 'ended') return SHARE_ENDED
  if (connection.kind === 'unavailable') return connection.reason === 'access-denied' ? ACCESS_DENIED : UNAVAILABLE
  return null
}

export function replacementStatusLabel(status: ReplacementStatus, t = receiverCopy.en.connection): string {
  return status === 'selected' ? t.replacementSelected : t.findingReplacement(status.path)
}
