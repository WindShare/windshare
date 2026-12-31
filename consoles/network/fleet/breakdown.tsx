import { useState, type ReactNode } from 'react'
import { Icon } from '../../ui/Icon'

export function Breakdown({ className, title, coverage, summary, children, disclosure }: {
  className: string; title: string; coverage?: ReactNode; summary: ReactNode; children: ReactNode
  disclosure?: { open: boolean; toggle: (open: boolean) => void }
}) {
  const [open, toggle] = useState(false)
  const state = disclosure ?? { open, toggle }
  return <details className={`fleet-breakdown ${className}`} open={state.open} onToggle={event => {
    if (event.currentTarget.open !== state.open) state.toggle(event.currentTarget.open)
  }}>
    <summary>
      <span className="breakdown-title"><strong>{title}</strong> {coverage}</span>
      {summary}
      <Icon name="down" size={16} />
    </summary>
    {state.open && <div className="breakdown-body">{children}</div>}
  </details>
}
