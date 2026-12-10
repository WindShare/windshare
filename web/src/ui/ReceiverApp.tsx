import { useState, useSyncExternalStore } from 'react'
import type { ReceiverController } from './controller'
import { ReceiverHeading } from './receiver-presentation/ReceiverHeading'
import { ReceiverBrowsing } from './receiver-presentation/ReceiverBrowsing'
import { ReportLink } from './receiver-presentation/ReportLink'
import { ReceiverActivity, ReceiverDownloads, ReceiverPrimarySaving } from './receiver-presentation/ReceiverTasks'
import { AppShell } from './shell/AppShell'

const EMPTY_DISMISSED_TASKS: ReadonlySet<string> = new Set()

export function ReceiverApp({ controller }: { readonly controller: ReceiverController }) {
  const source = controller.presentation.shareScope
  const { kind, visitId } = useSyncExternalStore(source.subscribe, source.getSnapshot, source.getSnapshot)
  const [downloadsOpen, setDownloadsOpen] = useState(false)
  const handleDownloadsOpenChange = (open: boolean) => {
    if (open && !downloadsOpen) void controller.refreshDownloads()
    setDownloadsOpen(open)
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
  return <AppShell
    className={`receiver-content-${kind}`}
    leadingActions={<ReportLink source={controller.presentation.report} />}
    trailingActions={<ReceiverDownloads controller={controller} open={downloadsOpen} onOpenChange={handleDownloadsOpenChange} />}
  >
    <ReceiverHeading controller={controller} actions={<ReceiverPrimarySaving controller={controller} dismissedTaskKeys={dismissedTaskKeys} />} />
    <ReceiverActivity
      controller={controller}
      openDownloads={() => handleDownloadsOpenChange(true)}
      dismissedTaskKeys={dismissedTaskKeys}
      onDismissTask={dismissTask}
    />
    <ReceiverBrowsing controller={controller} />
  </AppShell>
}
