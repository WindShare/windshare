import { useRef, useState, type KeyboardEvent } from 'react'
import { PortalIcon } from '../portal/PortalIcon'
import { PORTAL_LINKS, SUPPORT_EMAIL } from '../portal/navigation'
import { usePreferences } from '../preferences/use-preferences'
import { AlipayPanel } from './AlipayPanel'
import { DirectCryptoPanel } from './DirectCryptoPanel'
import { WeChatPanel } from './WeChatPanel'
import { CryptoCheckoutForm } from './CryptoCheckoutForm'
import { useCheckoutDraft } from './use-checkout-draft'
import {
  DEFAULT_DIRECT_WALLET_ID,
  KOFI_PAGE_URL,
  canCreateCryptoIntent,
  type CryptoWalletId,
} from './config'
import { useDonateCopy } from './locales/use-donate-copy'

type DonateChannel = 'alipay' | 'wechat' | 'kofi' | 'crypto'
type CryptoSubMode = 'direct' | 'checkout'

const CHANNELS: readonly DonateChannel[] = ['alipay', 'wechat', 'kofi', 'crypto']

interface DonateActionsProps {
  readonly submittedFromCheckout: boolean
}

export function DonateActions({
  submittedFromCheckout,
}: DonateActionsProps) {
  const { language } = usePreferences()
  const t = useDonateCopy()
  const [selectedChannel, setSelectedChannel] = useState<DonateChannel | null>(null)
  const checkoutDraft = useCheckoutDraft()
  const [cryptoMode, setCryptoMode] = useState<CryptoSubMode>('direct')
  const [selectedCoin, setSelectedCoin] = useState<CryptoWalletId>(DEFAULT_DIRECT_WALLET_ID)
  const tabRefs = useRef<Array<HTMLButtonElement | null>>([])

  const defaultChannel: DonateChannel = language === 'zh-CN' ? 'alipay' : 'kofi'
  const activeChannel = selectedChannel ?? defaultChannel
  const hostedCryptoAllowed = typeof window !== 'undefined'
    && canCreateCryptoIntent(window.location.origin, { allowLocalhost: import.meta.env.DEV })

  const handleTabKeyDown = (event: KeyboardEvent<HTMLButtonElement>, index: number) => {
    let nextIndex: number | null = null
    if (event.key === 'ArrowRight') nextIndex = (index + 1) % CHANNELS.length
    else if (event.key === 'ArrowLeft') nextIndex = (index - 1 + CHANNELS.length) % CHANNELS.length
    else if (event.key === 'Home') nextIndex = 0
    else if (event.key === 'End') nextIndex = CHANNELS.length - 1
    if (nextIndex === null) return

    event.preventDefault()
    const target = CHANNELS[nextIndex]
    if (target !== undefined) {
      setSelectedChannel(target)
      tabRefs.current[nextIndex]?.focus()
    }
  }

  const tabLabels: Readonly<Record<DonateChannel, string>> = {
    alipay: t.tabAlipay,
    wechat: t.tabWeChat,
    kofi: t.tabKofi,
    crypto: t.tabCrypto,
  }

  return (
    <section className="donate-card donate-actions-card" aria-label={t.actionRegion}>
      <header className="donate-header">
        <h1 className="donate-title">{t.title}</h1>
        <p className="donate-subtitle">{t.subtitle}</p>
      </header>

      {submittedFromCheckout && (
        <div className="donate-submitted-banner" role="status">
          <div className="donate-submitted-title">
            <PortalIcon name="check" size={16} />
            <strong>{t.submittedBannerTitle}</strong>
          </div>
          <p>{t.submittedBannerBody}</p>
        </div>
      )}

      <div className="donate-tabs" role="tablist" aria-label={t.channelsLabel}>
        {CHANNELS.map((channel, index) => {
          const isSelected = activeChannel === channel
          return (
            <button
              key={channel}
              ref={node => { tabRefs.current[index] = node }}
              id={`donate-tab-${channel}`}
              type="button"
              role="tab"
              aria-selected={isSelected}
              aria-controls={`donate-panel-${channel}`}
              tabIndex={isSelected ? 0 : -1}
              className="donate-tab-btn"
              onClick={() => setSelectedChannel(channel)}
              onKeyDown={event => handleTabKeyDown(event, index)}
            >
              {tabLabels[channel]}
            </button>
          )
        })}
      </div>

      <div className="donate-panel-body">
        {activeChannel === 'alipay' && (
          <div
            id="donate-panel-alipay"
            role="tabpanel"
            aria-labelledby="donate-tab-alipay"
            className="donate-panel-stack"
          >
            <AlipayPanel />
          </div>
        )}

        {activeChannel === 'wechat' && (
          <div
            id="donate-panel-wechat"
            role="tabpanel"
            aria-labelledby="donate-tab-wechat"
            className="donate-panel-stack"
          >
            <WeChatPanel />
          </div>
        )}

        {activeChannel === 'kofi' && (
          <div
            id="donate-panel-kofi"
            role="tabpanel"
            aria-labelledby="donate-tab-kofi"
            className="donate-panel-stack"
          >
            <a
              href={KOFI_PAGE_URL}
              target="_blank"
              rel="noopener noreferrer"
              className="portal-btn-primary donate-cta-link"
            >
              <span>{t.kofiCta}</span>
              <PortalIcon name="arrow" size={18} />
            </a>
            <p className="donate-note">{t.kofiNotice}</p>
          </div>
        )}

        {activeChannel === 'crypto' && (
          <div
            id="donate-panel-crypto"
            role="tabpanel"
            aria-labelledby="donate-tab-crypto"
            className="donate-panel-stack"
          >
            {hostedCryptoAllowed ? (
              <>
                <div
                  className="donate-submodes"
                  role="group"
                  aria-label={t.cryptoModeLabel}
                >
                  <button
                    type="button"
                    className="donate-submode-btn"
                    aria-pressed={cryptoMode === 'direct'}
                    onClick={() => setCryptoMode('direct')}
                  >
                    {t.subModeDirect}
                  </button>
                  <button
                    type="button"
                    className="donate-submode-btn"
                    aria-pressed={cryptoMode === 'checkout'}
                    onClick={() => setCryptoMode('checkout')}
                  >
                    {t.subModeWall}
                  </button>
                </div>
                {cryptoMode === 'direct' ? (
                  <DirectCryptoPanel
                    selectedCoin={selectedCoin}
                    onSelectCoin={setSelectedCoin}
                    showSelfHostFooter={false}
                  />
                ) : (
                  <CryptoCheckoutForm draft={checkoutDraft} onSwitchToDirect={() => setCryptoMode('direct')} />
                )}
              </>
            ) : (
              <DirectCryptoPanel
                selectedCoin={selectedCoin}
                onSelectCoin={setSelectedCoin}
                showSelfHostFooter
              />
            )}
          </div>
        )}
      </div>
      <p className="donate-support-note">
        {t.supportPrefix}{' '}
        <a className="donate-support-link" href={PORTAL_LINKS.supportEmail}>
          {SUPPORT_EMAIL}
        </a>
      </p>
    </section>
  )
}
