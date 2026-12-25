import { useId, type ReactNode } from 'react'
import { PublicShareId } from '../connection/PublicShareId'
import { receiverCopy } from '../locales/receiver'
import { usePreferences } from '../preferences/use-preferences'
import type { Breadcrumb, ReceiverFailure } from '../model'
import { choiceLabel, presentSaveUnavailable, saveAlternativeNotice, saveAlternativeTarget, saveFailureDescription } from '../saving'

function SaveAlternativeNotice({ failure, language, breadcrumbs, onRetryAlternative }: {
  readonly failure: Extract<ReceiverFailure, { readonly kind: 'save-alternative' }>
  readonly language: ReturnType<typeof usePreferences>['language']
  readonly breadcrumbs: readonly Breadcrumb[] | undefined
  readonly onRetryAlternative?: (attemptId: string) => void
}) {
  const descriptionId = useId()
  const saving = receiverCopy[language].saving
  const target = saveAlternativeTarget(failure.choice, language, breadcrumbs)
  const notice = saveAlternativeNotice(failure.choice, language)
  return <div>
    <p id={descriptionId}>
      {target !== null && <>
        <bdi>{target.source}</bdi>
        {target.outputName !== null && <> → <bdi>{target.outputName}</bdi></>} ·{' '}
      </>}
      {saveFailureDescription(failure.reason, saving)} {notice}
    </p>
    {onRetryAlternative !== undefined && (
      <button type="button" className="quiet-action" aria-describedby={descriptionId}
        onClick={() => onRetryAlternative(failure.attemptId)}>
        {choiceLabel(failure.choice, language)}
      </button>
    )}
  </div>
}

function ShareSwitchFailureNotice({ failure, t }: {
  readonly failure: Extract<ReceiverFailure, { readonly kind: 'share-switch-failed' }>
  readonly t: typeof receiverCopy.en.failures
}) {
  const { cause, attemptedShareId } = failure
  return <div><p>{t.switchFailed}</p><details>
    <summary>{t.technical}</summary>
    <p>{t[cause.kind]}</p>{cause.detail}
    {attemptedShareId && <div className="failure-share-id">
      {t.attemptedShareId}<PublicShareId key={attemptedShareId} id={attemptedShareId} />
    </div>}
  </details></div>
}

export function FailureNotice({ failure, context, breadcrumbs, onRetryAlternative, children }: {
  readonly children?: ReactNode
  readonly failure: ReceiverFailure
  readonly context: 'open' | 'action' | 'directory' | 'preview' | 'frame'
  readonly breadcrumbs?: readonly Breadcrumb[]
  readonly onRetryAlternative?: (attemptId: string) => void
}) {
  const { language } = usePreferences()
  const t = receiverCopy[language].failures
  if (typeof failure === 'string') {
    return <div><p>{t[context]}</p><details><summary>{t.technical}</summary>{failure}{children}</details></div>
  }
  switch (failure.kind) {
    case 'share-switch-failed':
      return <ShareSwitchFailureNotice failure={failure} t={t} />
    case 'blocked':
      return <p>{receiverCopy[language].admission[failure.reason]}</p>
    case 'save-alternative':
      return <SaveAlternativeNotice
        failure={failure}
        language={language}
        breadcrumbs={breadcrumbs}
        {...(onRetryAlternative === undefined ? {} : { onRetryAlternative })}
      />
    case 'save-start-failed': {
      const saving = receiverCopy[language].saving
      return <div>
        <p><bdi>{failure.targetName}</bdi> · {saveFailureDescription(failure.reason, saving)}</p>
        {failure.recovery === 'retry-folder' && <p>{saving.retryFolder}</p>}
      </div>
    }
    case 'save-unavailable': {
      const saving = receiverCopy[language].saving
      const { description, desktopGuidance } = presentSaveUnavailable(failure.reason, saving)
      return <div>
        {failure.trigger !== undefined && <p>{saveFailureDescription(failure.trigger, saving)}</p>}
        <p>{description}</p>
        {desktopGuidance !== null && <p>{desktopGuidance}</p>}
      </div>
    }
    case 'source-changed':
      return <p>{failure.scope === 'directory' ? t.directorySourceChanged : t.fileSourceChanged}</p>
    case 'replacement-not-found':
      return <p>{t.replacementNotFound(failure.path)}</p>
    case 'restore-target-missing':
      return <p>{t.restoreTargetMissing(failure.directoryLabel)}</p>
    default:
      return <div><p>{t[failure.kind]}</p><details><summary>{t.technical}</summary>{failure.detail}{children}</details></div>
  }
}
