import type { ReactNode } from 'react'
import { WindShareMark } from '../brand/WindShareMark'
import { shellCopy } from '../locales/shell'
import { AppearanceToggle } from '../preferences/AppearanceToggle'
import { LanguageSelect } from '../preferences/LanguageSelect'
import { useCopy } from '../preferences/use-preferences'
import './shell-frame.css'

export function AppShell({
  className,
  leadingActions,
  trailingActions,
  children,
}: {
  readonly className?: string
  readonly leadingActions?: ReactNode
  readonly trailingActions?: ReactNode
  readonly children?: ReactNode
}) {
  const t = useCopy(shellCopy)
  const shellClass = className ? `receiver-shell ${className}` : 'receiver-shell'
  return <main className={shellClass}>
    <header className="receiver-header">
      <div className="receiver-header-inner">
        <a className="brand" href="/" aria-label={t.home}>
          <WindShareMark size={32} />
          <span>WindShare</span>
        </a>
        <div className="receiver-header-actions">
          {leadingActions}
          <LanguageSelect className="receiver-language" />
          <AppearanceToggle />
          {trailingActions}
        </div>
      </div>
    </header>
    <div className="share-workspace">{children}</div>
  </main>
}
