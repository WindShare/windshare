import { useId, type CSSProperties, type ReactNode } from 'react'
import { ReceiverIcon, type ReceiverIconName } from '../receiver-presentation/ReceiverIcon'
import './focused-stage.css'

export type FocusedCardTone = 'connecting' | 'paused' | 'error'

/**
 * Live-region placement for a focused status card:
 * - `'status'`: polite live container wrapping heading and subtitle.
 * - `'alert-subtitle'`: assertive alert on the subtitle while keeping `<h1>` native.
 * - `'alert-card'`: assertive alert on the outer card when error details live in `body`.
 */
export type FocusedCardAnnouncement = 'status' | 'alert-subtitle' | 'alert-card'

interface FocusedStatusCardBaseProps {
  readonly cardClassName?: string
  readonly icon: ReceiverIconName
  readonly title: string
  readonly subtitle?: string | null
  readonly statusKey?: string
  readonly body?: ReactNode
  readonly actions?: ReactNode
  readonly actionsLayout?: 'pair' | 'triple'
  readonly footer?: ReactNode
}

export type FocusedStatusCardProps =
  | (FocusedStatusCardBaseProps & {
      readonly variant: 'connecting'
      readonly tone: 'connecting' | 'paused'
      readonly activeMotion: boolean
      readonly motionDelayMs?: number
      readonly preventPullRefresh?: boolean
      readonly announcement?: 'status'
    })
  | (FocusedStatusCardBaseProps & {
      readonly variant: 'status'
      readonly tone: 'paused' | 'error'
      readonly announcement?: FocusedCardAnnouncement
    })

export function FocusedStage({
  ariaLabelledBy,
  preventPullRefresh = false,
  children,
}: {
  readonly ariaLabelledBy: string
  readonly preventPullRefresh?: boolean
  readonly children?: ReactNode
}) {
  return <section
    className="focused-stage"
    aria-labelledby={ariaLabelledBy}
    data-prevent-pull-refresh={preventPullRefresh ? 'true' : undefined}
  >
    {children}
  </section>
}

export function FocusedStatusCard(props: FocusedStatusCardProps) {
  const titleId = useId()
  const {
    variant,
    tone,
    cardClassName,
    icon,
    title,
    subtitle = null,
    statusKey,
    body,
    actions,
    actionsLayout,
    footer,
  } = props
  const activeMotion = variant === 'connecting' && props.activeMotion
  const motionDelayMs = variant === 'connecting' ? (props.motionDelayMs ?? 0) : 0
  const preventPullRefresh = variant === 'connecting' && (props.preventPullRefresh ?? false)
  const announcement: FocusedCardAnnouncement = props.announcement ?? 'status'
  const cardRole = announcement === 'alert-card' ? 'alert' : undefined
  const statusRole = announcement === 'status' ? 'status' : undefined
  const subtitleRole = announcement === 'alert-subtitle' ? 'alert' : undefined
  const baseClass = variant === 'connecting' ? 'focused-card connecting-card' : 'focused-card'
  const cardClass = cardClassName === undefined ? baseClass : `${baseClass} ${cardClassName}`
  const cardStyle = activeMotion && motionDelayMs !== 0
    ? ({ '--connecting-motion-delay': `${motionDelayMs}ms` } as CSSProperties)
    : undefined

  return <FocusedStage ariaLabelledBy={titleId} preventPullRefresh={preventPullRefresh}>
    <div
      className={cardClass}
      role={cardRole}
      data-tone={tone}
      data-motion={activeMotion ? 'active' : 'calm'}
      style={cardStyle}
    >
      {activeMotion && <div className="connecting-beam" aria-hidden="true" />}
      <div className="focused-emblem" aria-hidden="true">
        <ReceiverIcon name={icon} />
      </div>
      {/* Keep native heading semantics on <h1> while status or fresh alert text announces cleanly. */}
      <div key={statusKey} className="focused-card-status" role={statusRole}>
        <h1 id={titleId} className="focused-card-title">{title}</h1>
        {subtitle !== null && (
          <p className="focused-card-subtitle" role={subtitleRole}>{subtitle}</p>
        )}
      </div>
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
