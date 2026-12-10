import { AppIcon } from '../controls/AppIcon'
import { FailureNotice } from '../controls/FailureNotice'
import { DiagnosticsEntry } from '../diagnostics/DiagnosticsEntry'
import { receiverCopy } from '../locales/receiver'
import { shellCopy } from '../locales/shell'
import type { ReceiverFailure } from '../model'
import { useCopy } from '../preferences/use-preferences'
import { FocusedStatusCard } from '../shell/FocusedStage'
import './initial-join.css'

function failureCardTitle(
  failure: ReceiverFailure,
  t: typeof receiverCopy.en.connection,
): string {
  if (typeof failure === 'string') return t.openFailureTitle
  switch (failure.kind) {
    case 'invalidLink': return t.invalidLinkTitle
    case 'relayAccessDenied': return t.relayAccessDenied
    case 'secureContext': return t.secureContextTitle
    case 'browserCatalogLimit': return t.browserCatalogLimitTitle
    default: return t.openFailureTitle
  }
}

export function InitialJoinFailureCard({
  failure,
  onEnterAnotherLink,
}: {
  readonly failure: ReceiverFailure
  readonly onEnterAnotherLink: () => void
}) {
  const t = useCopy(receiverCopy).connection
  const shell = useCopy(shellCopy)

  return <FocusedStatusCard
    variant="status"
    tone="error"
    cardClassName="initial-join-failure-card"
    announcement="alert-card"
    icon="alert"
    title={failureCardTitle(failure, t)}
    body={<div className="initial-join-failure-body">
      <FailureNotice failure={failure} context="open" />
    </div>}
    actions={<button type="button" className="primary-action" onClick={onEnterAnotherLink}>
      <AppIcon name="link" />
      <span>{t.enterAnotherLink}</span>
    </button>}
    footer={<>
      <a className="focused-footer-link" href="/">
        <AppIcon name="arrow-left" />
        <span>{shell.recoveryBackHome}</span>
      </a>
      <span className="focused-footer-dot" aria-hidden="true" />
      <DiagnosticsEntry label={t.exportDiagnostics} />
    </>}
  />
}
