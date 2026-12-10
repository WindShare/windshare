import { useEffect, useRef, useState, type FormEvent, type RefObject } from 'react'
import type { KeyInputCopy } from '../locales/key-input'
import type { KeySubmissionOutcome, PortalCommands } from '../portal/commands'

export type KeyFormFeedbackStatus =
  | 'idle'
  | 'reading'
  | 'opening'
  | 'pasted'
  | 'empty'
  | 'unavailable'
  | 'invalid'
  | 'failed'
  | 'requiresFullLink'

const ALERT_FEEDBACK_STATES = new Set<KeyFormFeedbackStatus>([
  'invalid',
  'failed',
  'requiresFullLink',
])

const OUTCOME_FEEDBACK: Record<Exclude<KeySubmissionOutcome, 'accepted' | 'ignored'>, KeyFormFeedbackStatus> = {
  invalid: 'invalid',
  failed: 'failed',
  'requires-full-link': 'requiresFullLink',
}

export interface KeySubmissionFormState {
  readonly value: string
  readonly feedbackStatus: KeyFormFeedbackStatus
  readonly invalid: boolean
  readonly alertFeedback: boolean
  readonly readingClipboard: boolean
  readonly submitting: boolean
  readonly canSubmit: boolean
  readonly handleChange: (nextValue: string) => void
  readonly handlePaste: () => Promise<void>
  readonly handleSubmit: (event: FormEvent<HTMLFormElement>) => void
}

export function formatKeyFormFeedback(
  status: KeyFormFeedbackStatus,
  copy: KeyInputCopy,
  options: Readonly<{ readonly actionLabel: string; readonly idleText?: string }>,
): string {
  switch (status) {
    case 'idle': return options.idleText ?? ''
    case 'reading': return copy.clipboardReading
    case 'opening': return copy.openingShare
    case 'pasted': return copy.clipboardPasted(options.actionLabel)
    case 'empty': return copy.clipboardEmpty
    case 'unavailable': return copy.clipboardUnavailable
    case 'invalid': return copy.invalidInput
    case 'failed': return copy.openShareFailed
    case 'requiresFullLink': return copy.openShareRequiresFullLink
  }
}

/**
 * Shared state machine for capability key/link submission forms across the
 * portal console and bare-route share recovery surfaces.
 */
export function useKeySubmissionForm(
  controller: PortalCommands,
  inputRef: RefObject<HTMLInputElement | null>,
): KeySubmissionFormState {
  const [value, setValue] = useState('')
  const [feedbackStatus, setFeedbackStatus] = useState<KeyFormFeedbackStatus>('idle')
  const pasteRequest = useRef(0)
  const submitRequest = useRef(0)

  useEffect(() => () => {
    pasteRequest.current += 1
    submitRequest.current += 1
  }, [])

  const handleChange = (nextValue: string) => {
    pasteRequest.current += 1
    submitRequest.current += 1
    setValue(nextValue)
    setFeedbackStatus('idle')
  }

  const handlePaste = async () => {
    const request = ++pasteRequest.current
    submitRequest.current += 1
    setFeedbackStatus('reading')
    try {
      const text = (await navigator.clipboard.readText()).trim()
      // Typing or submitting supersedes a pending clipboard permission request.
      if (request !== pasteRequest.current) return
      if (text.length > 0) setValue(text)
      setFeedbackStatus(text.length > 0 ? 'pasted' : 'empty')
    } catch {
      if (request !== pasteRequest.current) return
      setFeedbackStatus('unavailable')
    }
    inputRef.current?.focus()
  }

  const handleSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const key = value.trim()
    if (key.length === 0) return
    pasteRequest.current += 1
    const request = ++submitRequest.current
    const applyOutcome = (outcome: KeySubmissionOutcome) => {
      if (request !== submitRequest.current) return
      if (outcome === 'accepted') {
        setValue('')
        setFeedbackStatus('idle')
        return
      }
      if (outcome === 'ignored') {
        setFeedbackStatus('idle')
        return
      }
      // Keep rejected input visible so visitors can fix typos, retry transient errors, or paste a full link.
      setFeedbackStatus(OUTCOME_FEEDBACK[outcome])
      if (outcome === 'invalid' || outcome === 'requires-full-link') {
        inputRef.current?.focus()
      }
    }
    const outcome = controller.submitKey(key)
    if (typeof outcome === 'string') {
      applyOutcome(outcome)
      return
    }
    setFeedbackStatus('opening')
    void outcome.then(applyOutcome, () => applyOutcome('failed'))
  }

  return {
    value,
    feedbackStatus,
    invalid: feedbackStatus === 'invalid',
    alertFeedback: ALERT_FEEDBACK_STATES.has(feedbackStatus),
    readingClipboard: feedbackStatus === 'reading',
    submitting: feedbackStatus === 'opening',
    canSubmit: value.trim().length > 0 && feedbackStatus !== 'opening',
    handleChange,
    handlePaste,
    handleSubmit,
  }
}
