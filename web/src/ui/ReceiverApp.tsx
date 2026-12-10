import { useRef, useState, useSyncExternalStore, type RefObject } from 'react'
import { InitialJoinCard } from './connection/InitialJoinCard'
import { InitialJoinFailureCard } from './connection/InitialJoinFailureCard'
import type { ReceiverController } from './controller'
import { DetailSheet } from './controls/DetailSheet'
import { ConnectionDetails } from './experience/ConnectionDetails'
import { shareConnectionLabel } from './experience/share-presentation'
import { receiverCopy } from './locales/receiver'
import { useCopy } from './preferences/use-preferences'
import { ReceiverBrowsing } from './receiver-presentation/ReceiverBrowsing'
import { ReceiverHeading } from './receiver-presentation/ReceiverHeading'
import { ReceiverActivity, ReceiverDownloads, ReceiverPrimarySaving } from './receiver-presentation/ReceiverTasks'
import { ReportLink } from './receiver-presentation/ReportLink'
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
  isShareRoute,
}: {
  readonly controller: ReceiverController
  readonly isShareRoute: boolean
}) {
  const source = controller.presentation.connection
  const { error } = useSyncExternalStore(source.subscribe, source.getSnapshot, source.getSnapshot)
  if (error === null) return null
  return <InitialJoinFailureCard
    failure={error}
    onEnterAnotherLink={() => controller.dismissJoinFailure()}
    isShareRoute={isShareRoute}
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
    <ConnectionDetails status={label} path={snapshot.pathActivity} />
  </DetailSheet>
}

export function ReceiverApp({
  controller,
  downloadsOpen,
  onDownloadsOpenChange,
  isShareRoute = true,
}: {
  readonly controller: ReceiverController
  readonly downloadsOpen: boolean
  readonly onDownloadsOpenChange: (open: boolean) => void
  readonly isShareRoute?: boolean
}) {
  const scopeSource = controller.presentation.shareScope
  const stageSource = controller.presentation.viewStage
  const { kind, visitId } = useSyncExternalStore(scopeSource.subscribe, scopeSource.getSnapshot, scopeSource.getSnapshot)
  const viewStage = useSyncExternalStore(stageSource.subscribe, stageSource.getSnapshot, stageSource.getSnapshot)
  const [detailsOpen, setDetailsOpen] = useState(false)
  const detailsInvoker = useRef<HTMLButtonElement>(null)
  const canShowDetails = viewStage === 'joining' || viewStage === 'workspace'
  // Dismiss the connection details sheet immediately when leaving active connection stages
  // (e.g. joining -> join-failed) so no stale sheet lingers or ghost-reopens on a later link.
  if (detailsOpen && !canShowDetails) {
    setDetailsOpen(false)
  }
  const openDetails = (element: HTMLButtonElement) => {
    detailsInvoker.current = element
    controller.recordExperienceIntent('open-connection-details')
    setDetailsOpen(true)
  }
  const closeDetails = () => {
    controller.recordExperienceIntent('close-details')
    setDetailsOpen(false)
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
    leadingActions={<ReportLink source={controller.presentation.report} />}
    trailingActions={<ReceiverDownloads controller={controller} open={downloadsOpen} onOpenChange={onDownloadsOpenChange} />}
  >
    {viewStage === 'joining' && <ReceiverJoiningStage controller={controller} onOpenDetails={openDetails} />}
    {viewStage === 'join-failed' && <ReceiverJoinFailureStage controller={controller} isShareRoute={isShareRoute} />}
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
    {canShowDetails && detailsOpen && <ReceiverConnectionDetailsSheet
      controller={controller}
      returnFocus={detailsInvoker}
      onClose={closeDetails}
    />}
  </AppShell>
}
