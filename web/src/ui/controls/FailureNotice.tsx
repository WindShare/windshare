import type { ReactNode } from 'react'
import { PublicShareId } from '../connection/PublicShareId'
import { receiverCopy } from '../locales/receiver'
import { usePreferences } from '../preferences/use-preferences'
import type { ReceiverFailure } from '../model'
import { choiceLabel, presentSaveUnavailable } from '../saving'

function SaveAlternativeNotice({ failure, language, onRetryAlternative }: {
  readonly failure: Extract<ReceiverFailure, { readonly kind: 'save-alternative' }>
  readonly language: ReturnType<typeof usePreferences>['language']
  readonly onRetryAlternative?: (attemptId: string) => void
}) {
  const saving = receiverCopy[language].saving
  const headline = {
    'folder-picker-unavailable': saving.folderPickerUnavailable,
    'folder-not-selected': saving.folderNotSelected,
    'resumable-storage-full': saving.resumableStorageFull,
  }[failure.reason]
  return <div>
    <p>{headline} {failure.choice.resumeSupport === 'none' && saving.quickRetryNotice}</p>
    {onRetryAlternative !== undefined && (
      <button type="button" className="quiet-action" onClick={() => onRetryAlternative(failure.attemptId)}>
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

export function FailureNotice({ failure, context, onRetryAlternative, children }: {
  readonly children?: ReactNode
  readonly failure: ReceiverFailure
  readonly context: 'open' | 'action' | 'directory' | 'preview' | 'frame'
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
        {...(onRetryAlternative === undefined ? {} : { onRetryAlternative })}
      />
    case 'save-unavailable': {
      const saving = receiverCopy[language].saving
      const { description, desktopGuidance } = presentSaveUnavailable(failure.reason, saving, failure.trigger)
      return <div>
        {failure.trigger === 'folder-picker-unavailable' && <p>{saving.folderPickerUnavailable}</p>}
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
