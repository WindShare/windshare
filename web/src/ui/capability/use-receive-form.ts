import { useCallback, useLayoutEffect, useRef, useState, type FormEvent, type RefObject } from 'react'
import type { KeyInputCopy } from '../locales/key-input'
import { pickupInput } from './pickup-input'
import type { ReceiveCommands, ReceiveEntry, ReceiveOutcome } from './receive-entry'

type Feedback =
  | 'idle' | 'reading' | 'opening' | 'checking' | 'pasted' | 'empty' | 'unavailable'
  | Exclude<ReceiveOutcome, 'accepted' | 'ignored'>

export function formatReceiveFeedback(
  status: Feedback,
  copy: KeyInputCopy,
  actionLabel: string,
): string {
  switch (status) {
    case 'idle': return ''
    case 'reading': return copy.clipboardReading
    case 'opening': return copy.openingShare
    case 'checking': return copy.checkingCode
    case 'pasted': return copy.clipboardPasted(actionLabel)
    case 'empty': return copy.clipboardEmpty
    case 'unavailable': return copy.clipboardUnavailable
    case 'invalid': return copy.invalidInput
    case 'failed': return copy.openShareFailed
    case 'requires-full-link': return copy.openShareRequiresFullLink
    case 'malformed-code': return copy.pickupTitle
    case 'invalid-code': return copy.invalidCode
    case 'pickup-unavailable': return copy.pickupUnavailable
    case 'pickup-blocked': return copy.pickupBlocked
    case 'pickup-busy': return copy.pickupBusy
    case 'pickup-network': return copy.pickupNetwork
    case 'pickup-uncertain': return copy.pickupUncertain
  }
}

export function useReceiveForm(
  controller: ReceiveCommands,
  inputRef: RefObject<HTMLInputElement | null>,
  entry: ReceiveEntry,
  active = true,
) {
  const [value, setValue] = useState('')
  const [feedbackStatus, setFeedbackStatus] = useState<Feedback>('idle')
  const revision = useRef(0)
  const submitting = feedbackStatus === 'opening' || feedbackStatus === 'checking'
  const isCode = entry === 'pickup' || (entry === 'portal' && pickupInput(value) !== null)

  const cancel = useCallback(() => {
    revision.current++
    controller.cancelSubmission()
    setFeedbackStatus('idle')
  }, [controller])

  // The portal keeps inactive panels mounted. Stop the proof before a hidden
  // form can spend a one-time code, but keep the draft available for edits.
  useLayoutEffect(() => active ? cancel : undefined, [active, cancel])

  const handleChange = (nextValue: string) => {
    cancel()
    setValue(nextValue)
  }

  const handlePaste = async () => {
    cancel()
    const request = revision.current
    setFeedbackStatus('reading')
    try {
      const text = (await navigator.clipboard.readText()).trim()
      if (request !== revision.current) return
      if (text.length > 0) setValue(text)
      setFeedbackStatus(text.length > 0 ? 'pasted' : 'empty')
    } catch {
      if (request !== revision.current) return
      setFeedbackStatus('unavailable')
    }
    inputRef.current?.focus()
  }

  const handleSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const input = value.trim()
    if (!active || !input || submitting) return
    const request = ++revision.current
    const applyOutcome = (outcome: ReceiveOutcome) => {
      if (request !== revision.current) return
      if (outcome === 'accepted') setValue('')
      setFeedbackStatus(outcome === 'accepted' || outcome === 'ignored' ? 'idle' : outcome)
      if (outcome === 'invalid' || outcome === 'invalid-code' || outcome === 'malformed-code' || outcome === 'requires-full-link') {
        inputRef.current?.focus()
      }
    }
    const outcome = controller.submitReceive(input)
    if (typeof outcome === 'string') {
      applyOutcome(outcome)
      return
    }
    setFeedbackStatus(isCode ? 'checking' : 'opening')
    void outcome.then(applyOutcome, () => applyOutcome(isCode ? 'pickup-network' : 'failed'))
  }

  return {
    value, feedbackStatus, isCode, submitting,
    invalid: feedbackStatus === 'invalid' || feedbackStatus === 'invalid-code' || feedbackStatus === 'malformed-code',
    alertFeedback: !['idle', 'reading', 'opening', 'checking', 'pasted', 'empty', 'unavailable'].includes(feedbackStatus),
    readingClipboard: feedbackStatus === 'reading',
    canSubmit: value.trim().length > 0 && !submitting,
    cancel, handleChange, handlePaste, handleSubmit,
  }
}
