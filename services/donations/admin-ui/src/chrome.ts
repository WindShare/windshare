import { h } from './dom'
import { icon, windMark, type IconName } from './icons'
import type { CopyCatalog } from './locales'
import {
  APPEARANCES,
  LANGUAGE_NAMES,
  SUPPORTED_LOCALES,
  isLocale,
  parseAppearance,
  type Appearance,
  type Locale,
} from './preferences'

export type NoticeKind = 'success' | 'warning' | 'error'
export type LocalizedText = (t: CopyCatalog) => string

export interface FeedbackNotice {
  readonly kind: NoticeKind
  readonly format: LocalizedText
}

const NOTICE_ICONS: Readonly<Record<NoticeKind, IconName>> = {
  success: 'check',
  warning: 'clock',
  error: 'alert',
}

export interface MastheadOptions {
  readonly locale: Locale
  readonly appearance: Appearance
  readonly authenticated: boolean
  readonly t: CopyCatalog
  readonly onSelectLocale: (locale: Locale) => void
  readonly onSelectAppearance: (appearance: Appearance) => void
  readonly onSignOut: () => void
}

function buildLanguageControl(options: MastheadOptions): HTMLElement {
  const { locale, t, onSelectLocale } = options
  const select = h('select', {
    attrs: { 'aria-label': t.language },
    on: {
      change: event => {
        const value = (event.currentTarget as HTMLSelectElement).value
        if (isLocale(value)) onSelectLocale(value)
      },
    },
  })
  for (const code of SUPPORTED_LOCALES) {
    const opt = h('option', { attrs: { value: code, lang: code } }, LANGUAGE_NAMES[code])
    opt.selected = code === locale
    select.appendChild(opt)
  }
  return h(
    'label',
    { className: 'preference language', title: t.language },
    icon('globe', 16),
    h('span', { attrs: { 'aria-hidden': 'true' } }, LANGUAGE_NAMES[locale]),
    icon('down', 13),
    select,
  )
}

function buildAppearanceControl(options: MastheadOptions): HTMLElement {
  const { appearance, t, onSelectAppearance } = options
  const select = h('select', {
    attrs: { 'aria-label': t.appearance },
    on: {
      change: event => {
        onSelectAppearance(parseAppearance((event.currentTarget as HTMLSelectElement).value))
      },
    },
  })
  for (const mode of APPEARANCES) {
    const opt = h('option', { attrs: { value: mode } }, t.appearanceOptions[mode])
    opt.selected = mode === appearance
    select.appendChild(opt)
  }
  return h(
    'label',
    {
      className: 'preference appearance',
      title: `${t.appearance} · ${t.appearanceOptions[appearance]}`,
    },
    icon(appearance, 17),
    h('span', { className: 'sr-only' }, t.appearanceOptions[appearance]),
    select,
  )
}

export function renderMasthead(options: MastheadOptions): HTMLElement {
  const { authenticated, t, onSignOut } = options
  const accountTools = authenticated
    ? h(
      'div',
      { className: 'mast-account' },
      h(
        'button',
        {
          className: 'quiet',
          title: t.signOut,
          attrs: {
            type: 'button',
            'aria-label': t.signOut,
          },
          on: { click: onSignOut },
        },
        icon('logout', 16),
        h('span', null, t.signOut),
      ),
    )
    : null

  return h(
    'header',
    { className: 'masthead' },
    h(
      'div',
      { className: 'mast-inner' },
      h(
        'div',
        { className: 'brand' },
        windMark(),
        h(
          'div',
          { className: 'brand-type' },
          h('span', { className: 'wordmark' }, 'WindShare'),
          h('span', { className: 'area' }, t.areaTitle),
        ),
      ),
      h(
        'div',
        { className: 'mast-tools' },
        buildLanguageControl(options),
        buildAppearanceControl(options),
        accountTools,
      ),
    ),
  )
}

export interface WorkspaceBarOptions {
  readonly activeTab: 'donations' | 'settings' | 'codes'
  readonly pendingCount: number
  readonly settingsAttention: boolean
  readonly afdianSyncConfigured: boolean
  readonly syncing: boolean
  readonly refreshing: boolean
  readonly refreshDisabled?: boolean
  readonly t: CopyCatalog
}

export interface WorkspaceBarCallbacks {
  readonly onOpenManualDialog: () => void
  readonly onSyncAfdian: () => void
  readonly onRefresh: () => void
}

export interface WorkspaceBarHandle {
  readonly element: HTMLElement
  update(options: WorkspaceBarOptions): void
}

function setCurrentPage(link: HTMLAnchorElement, active: boolean): void {
  if (active) link.setAttribute('aria-current', 'page')
  else link.removeAttribute('aria-current')
}

function createActionButton(
  className: string | undefined,
  initialIcon: IconName,
  onClick: () => void,
): {
  readonly button: HTMLButtonElement
  readonly iconSlot: HTMLSpanElement
  readonly text: HTMLSpanElement
  setIcon(name: IconName): void
} {
  let activeIcon = initialIcon
  const iconSlot = h('span', null, icon(initialIcon, 16))
  const text = h('span', { className: 'action-text' })
  const button = h(
    'button',
    {
      ...(className === undefined ? {} : { className }),
      attrs: { type: 'button' },
      on: { click: onClick },
    },
    iconSlot,
    text,
  )
  return {
    button,
    iconSlot,
    text,
    setIcon(name: IconName): void {
      if (name === activeIcon) return
      activeIcon = name
      iconSlot.replaceChildren(icon(name, 16))
    },
  }
}

export function createWorkspaceBar(
  initial: WorkspaceBarOptions,
  callbacks: WorkspaceBarCallbacks,
): WorkspaceBarHandle {
  const donationsLabel = document.createTextNode('')
  const pendingPill = h('span', { className: 'nav-pill-count' })
  const donationsLink = h('a', { attrs: { href: '#donations' } }, icon('heart', 16), donationsLabel, pendingPill)

  const codesLabel = document.createTextNode('')
  const codesLink = h('a', { attrs: { href: '#codes' } }, icon('ticket', 16), codesLabel)

  const settingsLabel = document.createTextNode('')
  const attentionDot = h('span', { className: 'nav-dot', attrs: { 'aria-hidden': 'true' } })
  const settingsLink = h('a', { attrs: { href: '#settings' } }, icon('sliders', 16), settingsLabel, attentionDot)

  const nav = h('nav', { className: 'workspace-nav' }, donationsLink, codesLink, settingsLink)
  const add = createActionButton(undefined, 'plus', callbacks.onOpenManualDialog)
  const sync = createActionButton('secondary', 'sync', callbacks.onSyncAfdian)
  const refresh = createActionButton('quiet', 'refresh', callbacks.onRefresh)

  const element = h(
    'div',
    { className: 'workspace-bar' },
    nav,
    h('div', { className: 'workspace-actions' }, add.button, sync.button, refresh.button),
  )

  const update = (options: WorkspaceBarOptions): void => {
    const {
      activeTab,
      pendingCount,
      settingsAttention,
      afdianSyncConfigured,
      syncing,
      refreshing,
      refreshDisabled,
      t,
    } = options
    nav.setAttribute('aria-label', t.navLabel)

    donationsLabel.nodeValue = t.navDonations
    setCurrentPage(donationsLink, activeTab === 'donations')
    pendingPill.textContent = String(pendingCount)
    pendingPill.hidden = pendingCount <= 0

    codesLabel.nodeValue = t.navCodes
    setCurrentPage(codesLink, activeTab === 'codes')

    settingsLabel.nodeValue = t.navSettings
    setCurrentPage(settingsLink, activeTab === 'settings')
    attentionDot.hidden = !settingsAttention

    const onDonations = activeTab === 'donations'
    add.button.hidden = !onDonations
    add.button.title = t.addDonation
    add.button.setAttribute('aria-label', t.addDonation)
    add.text.textContent = t.addDonation

    const syncTitle = afdianSyncConfigured ? t.syncAfdian : t.syncNotConfigured
    sync.button.hidden = !onDonations
    sync.button.title = syncTitle
    sync.button.setAttribute('aria-label', syncTitle)
    sync.button.disabled = !afdianSyncConfigured || syncing || refreshing
    sync.setIcon(syncing ? 'loader' : 'sync')
    sync.text.textContent = syncing ? t.syncing : t.syncAfdian

    const refreshLabel = refreshing ? t.refreshing : t.refresh
    refresh.button.title = refreshLabel
    refresh.button.setAttribute('aria-label', refreshLabel)
    refresh.button.disabled = refreshing || syncing || refreshDisabled === true
    refresh.setIcon(refreshing ? 'loader' : 'refresh')
    refresh.text.textContent = refreshLabel
  }

  update(initial)
  return { element, update }
}

export function renderNotice(
  feedback: FeedbackNotice | null,
  t: CopyCatalog,
  onDismiss?: () => void,
): HTMLElement | null {
  if (feedback === null) return null
  return h(
    'div',
    {
      className: `notice ${feedback.kind}`,
      role: feedback.kind === 'error' ? 'alert' : 'status',
    },
    icon(NOTICE_ICONS[feedback.kind], 17),
    h('span', null, feedback.format(t)),
    onDismiss === undefined
      ? null
      : h(
        'button',
        {
          className: 'quiet',
          title: t.dismiss,
          attrs: { type: 'button', 'aria-label': t.dismiss },
          on: { click: onDismiss },
        },
        icon('close', 15),
      ),
  )
}

interface RecoveryAction {
  readonly message: string
  readonly label: string
  readonly run: () => void
}

export function renderReadError(
  error: LocalizedText | null,
  t: CopyCatalog,
  onRetry: () => void,
): HTMLElement | null {
  return error && renderRecovery({ message: error(t), label: t.retry, run: onRetry })
}

function renderRecovery(action: RecoveryAction): HTMLElement {
  return h(
    'div',
    { className: 'read-error' },
    icon('alert', 17),
    h('span', { role: 'alert' }, action.message),
    h('button', { className: 'quiet', attrs: { type: 'button' }, on: { click: action.run } }, action.label),
  )
}

export function renderSessionWait(
  title: string,
  t: CopyCatalog,
  recovery: RecoveryAction | null,
): HTMLElement {
  return h(
    'div',
    { className: 'focus-page' },
    h(
      'section',
      { className: 'focus-card' },
      h(
        'header',
        { className: 'focus-heading' },
        h(
          'div',
          { className: 'focus-context' },
          h('span', { className: 'context-icon' }, icon(recovery ? 'alert' : 'loader', 19)),
          t.adminRole,
        ),
        h('h1', null, title),
      ),
      h('div', { className: 'focus-body' }, recovery && renderRecovery(recovery)),
    ),
  )
}
