import type { ReactNode } from 'react'
import { WindShareMark } from '../brand/WindShareMark'
import { shellCopy } from '../locales/shell'
import { AppearanceToggle } from '../preferences/AppearanceToggle'
import { LanguageSelect } from '../preferences/LanguageSelect'
import { useCopy } from '../preferences/use-preferences'
import './shell-frame.css'

export function AppShell({
  className,
  homeHref = '/',
  bodyClassName,
  trailingActions,
  children,
}: {
  readonly className?: string
  readonly homeHref?: string
  readonly bodyClassName?: string
  readonly trailingActions?: ReactNode
  readonly children?: ReactNode
}) {
  const t = useCopy(shellCopy)
  const shellClass = className ? `app-shell ${className}` : 'app-shell'
  const bodyClass = bodyClassName ? `app-shell-body ${bodyClassName}` : 'app-shell-body'
  return <main className={shellClass}>
    <header className="app-shell-header">
      <div className="app-shell-header-inner">
        <a className="brand" href={homeHref} aria-label={t.home}>
          <WindShareMark size={32} />
          <span>WindShare</span>
        </a>
        <div className="app-shell-actions">
          <LanguageSelect className="app-shell-language" />
          <AppearanceToggle />
          {trailingActions}
        </div>
      </div>
    </header>
    <div className={bodyClass}>{children}</div>
  </main>
}
