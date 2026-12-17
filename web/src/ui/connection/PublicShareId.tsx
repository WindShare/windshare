import { useEffect, useState } from 'react'
import { AppIcon } from '../controls/AppIcon'
import { receiverCopy } from '../locales/receiver'
import { useCopy } from '../preferences/use-preferences'

const COPY_FEEDBACK_MS = 2_000

export function PublicShareId({ id }: { readonly id: string }) {
  const t = useCopy(receiverCopy).connection
  const [status, setStatus] = useState<'idle' | 'copying' | 'copied' | 'failed'>('idle')
  useEffect(() => {
    if (status !== 'copied') return
    const timer = setTimeout(() => setStatus('idle'), COPY_FEEDBACK_MS)
    return () => clearTimeout(timer)
  }, [status])

  async function copy() {
    setStatus('copying')
    try {
      await navigator.clipboard.writeText(id)
      setStatus('copied')
    } catch {
      setStatus('failed')
    }
  }

  return <span className="public-share-id" data-status={status}>
    <code dir="ltr">{id}</code>
    <button type="button" className="quiet-action" disabled={status === 'copying'}
      onClick={() => void copy()} aria-label={t.copyShareId} title={t.copyShareId}>
      <AppIcon name={status === 'copied' ? 'check' : 'clipboard'} />
    </button>
    <span aria-live="polite" aria-atomic="true" className="share-id-feedback">
      {status === 'copied' && t.shareIdCopied}
      {status === 'failed' && t.copyShareIdFailed}
    </span>
  </span>
}
