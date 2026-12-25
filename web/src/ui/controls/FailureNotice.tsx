import { useId, type ReactNode } from 'react'
import { PublicShareId } from '../connection/PublicShareId'
import { receiverCopy } from '../locales/receiver'
import { usePreferences } from '../preferences/use-preferences'
import type { Breadcrumb, ReceiverFailure } from '../model'
import { choiceLabel, presentSaveUnavailable, saveMethodSwitchNotice, saveRetryTarget, saveFailureDescription } from '../saving'

function SaveRetryNotice({ failure, language, breadcrumbs, onRetrySave }: {
  readonly failure: Extract<ReceiverFailure, { readonly kind: 'save-retry' }>
  readonly language: ReturnType<typeof usePreferences>['language']
  readonly breadcrumbs: readonly Breadcrumb[] | undefined
  readonly onRetrySave?: (attemptId: string) => void
}) {
  const descriptionId = useId()
  const saving = receiverCopy[language].saving
  const reselect = failure.action === 'reselect-folder'
  const target = saveRetryTarget(failure.choice, language, breadcrumbs)
    ?? (reselect ? { source: failure.targetName, outputName: null } : null)
  const notice = reselect ? null : saveMethodSwitchNotice(failure.choice, language)
  return <div>
    <p id={descriptionId}>
      {target !== null && <>
        <bdi>{target.source}</bdi>
        {target.outputName !== null && <> → <bdi>{target.outputName}</bdi></>} ·{' '}
      </>}
      {saveFailureDescription(failure.reason, saving)} {notice}
    </p>
    {reselect && <p>{saving.folderRetryGuidance}</p>}
    {onRetrySave !== undefined && (
      <button type="button" className="quiet-action" aria-describedby={descriptionId}
        onClick={() => onRetrySave(failure.attemptId)}>
        {reselect ? saving.reselectFolder : choiceLabel(failure.choice, language)}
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

export function FailureNotice({ failure, context, breadcrumbs, onRetrySave, children }: {
  readonly children?: ReactNode
  readonly failure: ReceiverFailure
  readonly context: 'open' | 'action' | 'directory' | 'preview' | 'frame'
  readonly breadcrumbs?: readonly Breadcrumb[]
  readonly onRetrySave?: (attemptId: string) => void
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
    case 'save-retry':
      return <SaveRetryNotice
        failure={failure}
        language={language}
        breadcrumbs={breadcrumbs}
        {...(onRetrySave === undefined ? {} : { onRetrySave })}
      />
    case 'save-start-failed': {
      const saving = receiverCopy[language].saving
      return <p><bdi>{failure.targetName}</bdi> · {saveFailureDescription(failure.reason, saving)}</p>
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
