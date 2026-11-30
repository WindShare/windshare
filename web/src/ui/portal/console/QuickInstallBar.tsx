import { useEffect, useRef, useState } from 'react'
import { PortalIcon } from '../PortalIcon'
import { usePortalCopy } from '../locales/use-portal-copy'

const COPY_FEEDBACK_MS = 2400
type CopyStatus = 'idle' | 'copying' | 'copied' | 'failed'

export function QuickInstallBar({ command }: { readonly command: string }) {
  const t = usePortalCopy()
  const [status, setStatus] = useState<CopyStatus>('idle')
  const commandRef = useRef<HTMLSpanElement>(null)

  useEffect(() => {
    if (status !== 'copied') return
    const timer = window.setTimeout(() => setStatus('idle'), COPY_FEEDBACK_MS)
    return () => window.clearTimeout(timer)
  }, [status])

  const selectCommandText = () => {
    const node = commandRef.current
    if (node === null || typeof window === 'undefined') return
    const selection = window.getSelection()
    if (selection === null) return
    const range = document.createRange()
    range.selectNodeContents(node)
    selection.removeAllRanges()
    selection.addRange(range)
  }

  const handleCodeClick = () => {
    // Preserve deliberate partial drag-selection (for example inspecting the script URL).
    if (typeof window !== 'undefined' && (window.getSelection()?.toString().length ?? 0) > 0) return
    selectCommandText()
  }

  const copy = async () => {
    setStatus('copying')
    try {
      await navigator.clipboard.writeText(command)
      setStatus('copied')
    } catch {
      selectCommandText()
      setStatus('failed')
    }
  }

  let buttonLabel = t.copyShort
  if (status === 'copying') buttonLabel = t.copying
  else if (status === 'copied') buttonLabel = t.copied
  else if (status === 'failed') buttonLabel = t.copyRetryShort

  return (
    <div className="portal-install-wrap">
      <div className="portal-install-bar" role="group" aria-label={t.quickInstall}>
        <code className="portal-install-code" title={command} onClick={handleCodeClick}>
          <span className="portal-install-prompt" aria-hidden="true">$ </span>
          <span ref={commandRef}>{command}</span>
        </code>
        <button
          type="button"
          className="portal-install-copy"
          onClick={() => { void copy() }}
          disabled={status === 'copying'}
          aria-label={status === 'idle' ? t.copyInstall : undefined}
        >
          <PortalIcon name={status === 'copied' ? 'check' : 'clipboard'} size={14} />
          <span>{buttonLabel}</span>
        </button>
      </div>
      {status === 'failed' && (
        <p className="portal-install-feedback" role="status">{t.copyFailed}</p>
      )}
    </div>
  )
}
