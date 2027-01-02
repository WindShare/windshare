import type { ReceiveEntry } from '../capability/receive-entry'
import { AppIcon } from '../controls/AppIcon'
import { FailureNotice } from '../controls/FailureNotice'
import { DiagnosticsEntry } from '../diagnostics/DiagnosticsEntry'
import { receiverCopy } from '../locales/receiver'
import { shellCopy } from '../locales/shell'
import type { ReceiverFailure } from '../model'
import { useCopy } from '../preferences/use-preferences'
import { FocusedStatusCard } from '../shell/FocusedStage'
import { PublicShareId } from './PublicShareId'
import { presentInitialJoinFailure } from './initial-join-presentation'
import './initial-join.css'

export function InitialJoinFailureCard({
  failure,
  publicShareId,
  onRetry,
  onEnterAnotherLink,
  entry,
}: {
  readonly failure: ReceiverFailure
  readonly publicShareId: string | null
  readonly onRetry: (() => void) | undefined
  readonly onEnterAnotherLink: () => void
  readonly entry: ReceiveEntry
}) {
  const t = useCopy(receiverCopy).connection
  const shell = useCopy(shellCopy)
  const model = presentInitialJoinFailure(failure, t, entry === 'share-recovery')

  return <FocusedStatusCard
    variant="status"
    tone="error"
    cardClassName="initial-join-failure-card"
    announcement="alert-card"
    icon="alert"
    title={model.title}
    body={<div className="initial-join-failure-body">
      <FailureNotice failure={failure} context="open">
        {publicShareId && <div className="failure-share-id">
          {t.publicShareId}<PublicShareId key={publicShareId} id={publicShareId} />
        </div>}
      </FailureNotice>
    </div>}
    actions={model.canTryAnotherLink ? <>
      {onRetry && <button type="button" className="primary-action" onClick={onRetry}>{t.retryNow}</button>}
      <button type="button" className={onRetry ? 'focused-secondary-action' : 'primary-action'} onClick={onEnterAnotherLink}>
        <AppIcon name="link" />
        <span>{entry === 'pickup' ? t.enterAnotherCode : t.enterAnotherLink}</span>
      </button>
    </> : undefined}
    footer={<>
      {model.showBackHome && <>
        <a className="focused-footer-link" href="/">
          <AppIcon name="arrow-left" />
          <span>{shell.recoveryBackHome}</span>
        </a>
        <span className="focused-footer-dot" aria-hidden="true" />
      </>}
      <DiagnosticsEntry label={t.exportDiagnostics} />
    </>}
  />
}
