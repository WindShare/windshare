import type { CSSProperties, ReactNode } from 'react'
import { ReceiverIcon, type ReceiverIconName } from '../receiver-presentation/ReceiverIcon'
import './focused-stage.css'

export type FocusedCardTone = 'connecting' | 'retrying' | 'paused' | 'error'

export function FocusedStage({
  ariaLabel,
  ariaLabelledBy,
  preventPullRefresh = false,
  children,
}: {
  readonly ariaLabel?: string
  readonly ariaLabelledBy?: string
  readonly preventPullRefresh?: boolean
  readonly children?: ReactNode
}) {
  return <section
    className="focused-stage"
    aria-label={ariaLabel}
    aria-labelledby={ariaLabelledBy}
    data-prevent-pull-refresh={preventPullRefresh ? 'true' : undefined}
  >
    {children}
  </section>
}

export function FocusedStatusCard({
  variant,
  tone,
  cardClassName,
  cardRole,
  activeMotion = false,
  motionDelayMs = 0,
  preventPullRefresh = false,
  icon,
  title,
  subtitle = null,
  alertSubtitle = false,
  statusKey,
  body,
  actions,
  actionsLayout,
  footer,
}: {
  readonly variant: 'connecting' | 'status'
  readonly tone: FocusedCardTone
  readonly cardClassName?: string
  readonly cardRole?: 'alert'
  readonly activeMotion?: boolean
  readonly motionDelayMs?: number
  readonly preventPullRefresh?: boolean
  readonly icon: ReceiverIconName
  readonly title: string
  readonly subtitle?: string | null
  readonly alertSubtitle?: boolean
  readonly statusKey?: string
  readonly body?: ReactNode
  readonly actions?: ReactNode
  readonly actionsLayout?: 'pair' | 'triple'
  readonly footer?: ReactNode
}) {
  const baseClass = variant === 'connecting' ? 'focused-card connecting-card' : 'focused-card'
  const cardClass = cardClassName === undefined ? baseClass : `${baseClass} ${cardClassName}`
  const cardStyle = activeMotion && motionDelayMs !== 0
    ? ({ '--connecting-motion-delay': `${motionDelayMs}ms` } as CSSProperties)
    : undefined

  return <FocusedStage ariaLabel={title} preventPullRefresh={preventPullRefresh}>
    <div
      className={cardClass}
      role={cardRole}
      data-tone={tone}
      data-motion={activeMotion ? 'active' : 'calm'}
      style={cardStyle}
    >
      {variant === 'connecting' && activeMotion && <div className="connecting-beam" aria-hidden="true" />}
      <div className="focused-emblem" aria-hidden="true">
        <ReceiverIcon name={icon} />
      </div>
      {/* Keep native heading semantics on <h1> while status or fresh alert text announces cleanly. */}
      {cardRole === 'alert' || alertSubtitle ? (
        <div key={statusKey} className="focused-card-status">
          <h1 className="focused-card-title">{title}</h1>
          {subtitle !== null && (
            <p className="focused-card-subtitle" role={alertSubtitle ? 'alert' : undefined}>{subtitle}</p>
          )}
        </div>
      ) : (
        <div key={statusKey} className="focused-card-status" role="status">
          <h1 className="focused-card-title">{title}</h1>
          {subtitle !== null && <p className="focused-card-subtitle">{subtitle}</p>}
        </div>
      )}
      {body}
      {actions !== undefined && actions !== null && (
        <div className="focused-card-actions" data-layout={actionsLayout}>
          {actions}
        </div>
      )}
      {footer !== undefined && footer !== null && (
        <div className="focused-card-footer">{footer}</div>
      )}
    </div>
  </FocusedStage>
}
