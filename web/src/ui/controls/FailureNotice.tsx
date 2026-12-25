import type { ReactNode } from 'react'
import { PublicShareId } from '../connection/PublicShareId'
import { receiverCopy } from '../locales/receiver'
import { usePreferences } from '../preferences/use-preferences'
import type { ReceiverFailure } from '../model'
import { choiceLabel, presentSaveUnavailable } from '../saving'

function SaveAlternativeNotice({ failure, language }: {
  readonly failure: Extract<ReceiverFailure, { readonly kind: 'save-alternative' }>
  readonly language: ReturnType<typeof usePreferences>['language']
}) {
  const saving = receiverCopy[language].saving
  const headline = failure.reason === 'folder-picker-unavailable'
    ? saving.folderPickerUnavailable
    : saving.resumableStorageFull
  return <div>
    <p>{headline} {failure.choice.resumeSupport === 'none' && saving.quickRetryNotice}</p>
    <button type="button" className="quiet-action" onClick={failure.retry}>{choiceLabel(failure.choice, language)}</button>
  </div>
}

export function FailureNotice({ failure, context, children }: {
  readonly children?: ReactNode
  readonly failure: ReceiverFailure
  readonly context: 'open' | 'action' | 'directory' | 'preview' | 'frame'
}) {
  const { language } = usePreferences()
  const t = receiverCopy[language].failures
  if (typeof failure !== 'string' && failure.kind === 'share-switch-failed') {
    const { cause, attemptedShareId } = failure
    return <div><p>{t.switchFailed}</p><details>
      <summary>{t.technical}</summary>
      <p>{t[cause.kind]}</p>{cause.detail}
      {attemptedShareId && <div className="failure-share-id">
        {t.attemptedShareId}<PublicShareId key={attemptedShareId} id={attemptedShareId} />
      </div>}
    </details></div>
  }
  if (typeof failure !== 'string' && failure.kind === 'blocked') return <p>{receiverCopy[language].admission[failure.reason]}</p>
  if (typeof failure !== 'string' && failure.kind === 'save-alternative') {
    return <SaveAlternativeNotice failure={failure} language={language} />
  }
  if (typeof failure !== 'string' && failure.kind === 'save-unavailable') {
    const saving = receiverCopy[language].saving
    const { description, desktopGuidance } = presentSaveUnavailable(failure.reason, saving)
    return <div>
      {failure.trigger === 'folder-picker-unavailable' && <p>{saving.folderPickerUnavailable}</p>}
      <p>{description}</p>
      {desktopGuidance !== null && <p>{desktopGuidance}</p>}
    </div>
  }
  if (typeof failure !== 'string' && failure.kind === 'source-changed') {
    return <p>{failure.scope === 'directory' ? t.directorySourceChanged : t.fileSourceChanged}</p>
  }
  if (typeof failure !== 'string' && failure.kind === 'replacement-not-found') {
    return <p>{t.replacementNotFound(failure.path)}</p>
  }
  if (typeof failure !== 'string' && failure.kind === 'restore-target-missing') {
    return <p>{t.restoreTargetMissing(failure.directoryLabel)}</p>
  }
  const message = t[typeof failure === 'string' ? context : failure.kind]
  const detail = typeof failure === 'string' ? failure : failure.detail
  return <div><p>{message}</p><details><summary>{t.technical}</summary>{detail}{children}</details></div>
}
