import { LanguageSelect } from './preferences/LanguageSelect'
import { AppearanceToggle } from './preferences/AppearanceToggle'
import { shellCopy } from './locales/shell'
import { useState, useSyncExternalStore } from 'react'
import type { ReceiverController } from './controller'
import { WindShareMark } from './brand/WindShareMark'
import { useCopy } from './preferences/use-preferences'
import { ReceiverHeading } from './receiver-presentation/ReceiverHeading'
import { ReceiverBrowsing } from './receiver-presentation/ReceiverBrowsing'
import { ReportLink } from './receiver-presentation/ReportLink'
import { ReceiverActivity, ReceiverDownloads, ReceiverPrimarySaving } from './receiver-presentation/ReceiverTasks'

const EMPTY_DISMISSED_TASKS: ReadonlySet<string> = new Set()

export function ReceiverApp({ controller }: { readonly controller: ReceiverController }) {
  const t = useCopy(shellCopy)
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
  return <main className={`receiver-shell receiver-content-${kind}`}>
    <header className="receiver-header">
      <div className="receiver-header-inner">
        <a className="brand" href="/" aria-label={t.home}><WindShareMark size={32} /><span>WindShare</span></a>
        <div className="receiver-header-actions">
          <ReportLink source={controller.presentation.report} />
          <LanguageSelect className="receiver-language" />
          <AppearanceToggle />
          <ReceiverDownloads controller={controller} open={downloadsOpen} onOpenChange={handleDownloadsOpenChange} />
        </div>
      </div>
    </header>
    <div className="share-workspace">
      <ReceiverHeading controller={controller} actions={<ReceiverPrimarySaving controller={controller} dismissedTaskKeys={dismissedTaskKeys} />} />
      <ReceiverActivity
        controller={controller}
        openDownloads={() => handleDownloadsOpenChange(true)}
        dismissedTaskKeys={dismissedTaskKeys}
        onDismissTask={dismissTask}
      />
      <ReceiverBrowsing controller={controller} />
    </div>
  </main>
}
