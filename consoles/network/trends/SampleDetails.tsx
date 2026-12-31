import type { ReactNode } from 'react'
import { Icon } from '../../ui/Icon'

export function SampleDetails({ label, children }: { label: string; children: ReactNode }) {
  return <details className="sample-details">
    <summary>{label}<Icon name="down" size={14} /></summary>
    <div>{children}</div>
  </details>
}
