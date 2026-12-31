import { useState, type ReactNode } from 'react'
import { Icon } from '../../ui/Icon'

export function Breakdown({ className, title, coverage, summary, children }: {
  className: string; title: string; coverage?: ReactNode; summary: ReactNode; children: ReactNode
}) {
  const [expanded, setExpanded] = useState(false)
  return <details className={`fleet-breakdown ${className}`} onToggle={event => setExpanded(event.currentTarget.open)}>
    <summary>
      <span className="breakdown-title"><strong>{title}</strong> {coverage}</span>
      {summary}
      <Icon name="down" size={16} />
    </summary>
    {expanded && <div className="breakdown-body">{children}</div>}
  </details>
}
