import { useEffect, useRef, useState } from 'react'
import type { Feedback } from '../../ui/activity'
import { Icon } from '../../ui/Icon'
import { Badge, DateStamp, Notice } from '../../ui/layout'
import { message } from '../../ui/locale'
import { useCopy } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import type { ObservedPeer } from '../model'
import { displayHost, relayStatusBadge } from './format'

function SelfReportedHints({ peer }: { peer: ObservedPeer }) {
  const t = useCopy(networkCopy)
  const items: { label: string; value: string }[] = []
  if (peer.zone) items.push({ label: t.zone, value: peer.zone })
  if (peer.region) items.push({ label: t.region, value: peer.region })
  if (peer.provider) items.push({ label: t.provider, value: peer.provider })
  if (peer.operator) items.push({ label: t.operator, value: peer.operator })
  if (items.length === 0) return null
  return <>
    <dt>{t.selfReportedHints}</dt>
    <dd><div className="community-hints">{items.map(item =>
      <span className="community-hint-chip" key={item.label}><span>{item.label}</span>{item.value}</span>,
    )}</div></dd>
  </>
}

export function PeerDialog({ peer, onClose }: { peer: ObservedPeer | null; onClose: () => void }) {
  const t = useCopy(networkCopy)
  const dialog = useRef<HTMLDialogElement>(null)
  const [feedback, setFeedback] = useState<Feedback | null>(null)
  const [copiedField, setCopiedField] = useState<'url' | 'key' | null>(null)

  useEffect(() => {
    const element = dialog.current
    if (!element) return
    if (peer && !element.open) element.showModal()
    else if (!peer && element.open) element.close()
  }, [peer])

  function close() {
    setFeedback(null)
    setCopiedField(null)
    onClose()
  }

  async function copy(field: 'url' | 'key', value: string) {
    try {
      await navigator.clipboard.writeText(value)
      setCopiedField(field)
      setFeedback({ kind: 'success', message: message(networkCopy, field === 'url' ? 'urlCopied' : 'keyCopied') })
    } catch {
      setCopiedField(null)
      setFeedback({ kind: 'error', message: message(networkCopy, 'copyValueFailed') })
    }
  }

  const badge = peer ? relayStatusBadge(peer) : null
  const services = peer ? peer.roles.map(role => role === 'stun' ? 'STUN' : t.publicRelay).join(' · ') : ''

  return <dialog ref={dialog} className="community-dialog" aria-labelledby="community-peer-title"
    onCancel={event => { event.preventDefault(); close() }}
    onClick={event => { if (event.target === event.currentTarget) close() }}>
    {peer && badge && <div className="community-dialog-body">
      <div className="community-dialog-head">
        <div className="community-dialog-title">
          <span className="row-icon"><Icon name="globe" size={20} /></span>
          <div>
            <h2 id="community-peer-title">{displayHost(peer.relay)}</h2>
            <div className="community-dialog-badges">
              <Badge tone={badge.tone}>{t[badge.key]}</Badge>
              {peer.ip_literal && <span className="ip-pill">IP</span>}
            </div>
          </div>
        </div>
      </div>

      <dl className="facts community-dialog-facts">
        <dt>{t.relayUrl}</dt><dd><code>{peer.relay}</code></dd>
        <dt>{t.publicNodeKey}</dt><dd><code>{peer.node_key}</code></dd>
        <dt>{t.services}</dt><dd>{services}</dd>
        <dt>{t.advertisedCapacity}</dt>
        <dd>{peer.capacity_mbps === null ? '—' : t.mbpsValue(peer.capacity_mbps)}</dd>
        {peer.stun.length > 0 && <>
          <dt>{t.stunEndpoints}</dt>
          <dd><div className="community-stun-list">{peer.stun.map(endpoint => <code key={endpoint}>{endpoint}</code>)}</div></dd>
        </>}
        <SelfReportedHints peer={peer} />
        <dt>{t.observedBy}</dt>
        <dd><div className="community-seed-tags">{peer.observed_by.map(alias => <span className="seed-tag" key={alias}>{alias}</span>)}</div></dd>
        <dt>{t.issuedAt}</dt><dd><DateStamp millis={peer.issued_at * 1000} /></dd>
        <dt>{t.descriptorExpires}</dt><dd><DateStamp millis={peer.expires_at * 1000} /></dd>
      </dl>

      <Notice feedback={feedback} />

      <div className="dialog-actions community-dialog-actions">
        <button type="button" className="secondary" onClick={() => { void copy('url', peer.relay) }}>
          <Icon name={copiedField === 'url' ? 'check' : 'copy'} size={17} />{t.copyUrl}
        </button>
        <button type="button" className="secondary" onClick={() => { void copy('key', peer.node_key) }}>
          <Icon name={copiedField === 'key' ? 'check' : 'copy'} size={17} />{t.copyKey}
        </button>
        <button type="button" onClick={close}>{t.close}</button>
      </div>
    </div>}
  </dialog>
}
