import { useRef, useState, useSyncExternalStore, type RefObject } from 'react'
import type { DocumentRuntimeViewProps } from '../document/owner'
import type { ReceiveEntry } from './capability/receive-entry'
import { InitialJoinCard } from './connection/InitialJoinCard'
import { InitialJoinFailureCard } from './connection/InitialJoinFailureCard'
import type { ReceiverController } from './controller'
import { DetailSheet } from './controls/DetailSheet'
import { ConnectionDetails } from './experience/ConnectionDetails'
import { shareConnectionLabel } from './experience/share-presentation'
import { receiverCopy } from './locales/receiver'
import { useCopy } from './preferences/use-preferences'
import { EndAccess } from './receiver-presentation/EndAccess'
import { ReceiverBrowsing } from './receiver-presentation/ReceiverBrowsing'
import { ReceiverHeading } from './receiver-presentation/ReceiverHeading'
import { ReceiverActivity, ReceiverDownloads, ReceiverPrimarySaving } from './receiver-presentation/ReceiverTasks'
import { AppShell } from './shell/AppShell'

const EMPTY_DISMISSED_TASKS: ReadonlySet<string> = new Set()

function ReceiverJoiningStage({
  controller,
  onOpenDetails,
}: {
  readonly controller: ReceiverController
  readonly onOpenDetails: (element: HTMLButtonElement) => void
}) {
  const source = controller.presentation.connection
  const snapshot = useSyncExternalStore(source.subscribe, source.getSnapshot, source.getSnapshot)
  return <InitialJoinCard
    key={snapshot.joinSessionId}
    connection={snapshot.connection}
    controller={controller}
    onOpenDetails={onOpenDetails}
  />
}

function ReceiverJoinFailureStage({
  controller,
  entry,
}: {
  readonly controller: ReceiverController
  readonly entry: ReceiveEntry
}) {
  const source = controller.presentation.connection
  const { error, publicShareId } = useSyncExternalStore(source.subscribe, source.getSnapshot, source.getSnapshot)
  if (error === null) return null
  return <InitialJoinFailureCard
    failure={error}
    entry={controller.isPickupVisit ? 'pickup' : entry}
    publicShareId={publicShareId}
    onRetry={controller.canRetryJoin ? () => controller.retryJoin() : undefined}
    onEnterAnotherLink={() => controller.dismissJoinFailure()}
  />
}

function ReceiverConnectionDetailsSheet({
  controller,
  returnFocus,
  onClose,
}: {
  readonly controller: ReceiverController
  readonly returnFocus: RefObject<HTMLButtonElement | null>
  readonly onClose: () => void
}) {
  const t = useCopy(receiverCopy).connection
  const source = controller.presentation.connection
  const snapshot = useSyncExternalStore(source.subscribe, source.getSnapshot, source.getSnapshot)
  const label = shareConnectionLabel(snapshot.connection, snapshot.phase, t)
  return <DetailSheet title={t.encryptionAndConnection} onClose={onClose} returnFocus={returnFocus}>
    <ConnectionDetails status={label} path={snapshot.pathActivity} publicShareId={snapshot.publicShareId} />
  </DetailSheet>
}

export function ReceiverApp({
  controller,
  downloadsOpen,
  onDownloadsOpenChange,
  onEndAccess,
  entry = 'share-recovery',
}: {
  readonly controller: ReceiverController
  readonly onEndAccess?: DocumentRuntimeViewProps['onEndAccess']
  readonly downloadsOpen: boolean
  readonly onDownloadsOpenChange: (open: boolean) => void
  readonly entry?: ReceiveEntry
}) {
  const scopeSource = controller.presentation.shareScope
  const stageSource = controller.presentation.viewStage
  const { kind, visitId, joinSessionId } = useSyncExternalStore(scopeSource.subscribe, scopeSource.getSnapshot, scopeSource.getSnapshot)
  const viewStage = useSyncExternalStore(stageSource.subscribe, stageSource.getSnapshot, stageSource.getSnapshot)
  const [detailsSession, setDetailsSession] = useState<number | null>(null)
  const detailsInvoker = useRef<HTMLButtonElement>(null)
  const canShowDetails = viewStage === 'joining' || viewStage === 'workspace'
  // A sheet opened for a pending link must never offer the restored share's ID for copying.
  const detailsOpen = canShowDetails && detailsSession === joinSessionId
  if (detailsSession !== null && !detailsOpen) setDetailsSession(null)
  const openDetails = (element: HTMLButtonElement) => {
    detailsInvoker.current = element
    controller.recordExperienceIntent('open-connection-details')
    setDetailsSession(joinSessionId)
  }
  const closeDetails = () => {
    controller.recordExperienceIntent('close-details')
    setDetailsSession(null)
  }
  // Scope dismissals to each monotonic share visit so A -> B -> A resets immediately with zero effect flash.
  const [dismissedState, setDismissedState] = useState<Readonly<{
    visitId: number
    keys: ReadonlySet<string>
  }>>(() => ({ visitId, keys: EMPTY_DISMISSED_TASKS }))
  const dismissedTaskKeys = dismissedState.visitId === visitId
    ? dismissedState.keys
    : EMPTY_DISMISSED_TASKS
  const dismissTask = (taskKey: string) => {
    setDismissedState(previous => {
      const current = previous.visitId === visitId ? previous.keys : EMPTY_DISMISSED_TASKS
      if (current.has(taskKey)) return previous
      const next = new Set(current)
      next.add(taskKey)
      return { visitId, keys: next }
    })
  }
  if (viewStage === 'idle') return null
  return <AppShell
    className={`receiver-shell receiver-content-${kind}`}
    bodyClassName="share-workspace"
    trailingActions={<>
      <ReceiverDownloads controller={controller} open={downloadsOpen} onOpenChange={onDownloadsOpenChange} />
      {viewStage === 'workspace' && controller.isPickupVisit && onEndAccess &&
        <EndAccess key={visitId} controller={controller} onEndAccess={onEndAccess} />}
    </>}
  >
    {viewStage === 'joining' && <ReceiverJoiningStage controller={controller} onOpenDetails={openDetails} />}
    {viewStage === 'join-failed' && <ReceiverJoinFailureStage controller={controller} entry={entry} />}
    {viewStage === 'workspace' && <>
      <ReceiverHeading
        controller={controller}
        actions={<ReceiverPrimarySaving controller={controller} dismissedTaskKeys={dismissedTaskKeys} />}
        onOpenDetails={openDetails}
      />
      <ReceiverActivity
        controller={controller}
        openDownloads={() => onDownloadsOpenChange(true)}
        dismissedTaskKeys={dismissedTaskKeys}
        onDismissTask={dismissTask}
      />
      <ReceiverBrowsing controller={controller} />
    </>}
    {detailsOpen && <ReceiverConnectionDetailsSheet
      controller={controller}
      returnFocus={detailsInvoker}
      onClose={closeDetails}
    />}
  </AppShell>
}
