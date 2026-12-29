import { useId, useLayoutEffect, useRef, useState } from 'react'
import type { Feedback } from '../../ui/activity'
import { Icon } from '../../ui/Icon'
import { Badge, DateStamp, Notice } from '../../ui/layout'
import { message } from '../../ui/locale'
import { useCopy } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { NodeVersion } from '../NodeVersion'
import type { ObservedPeer } from '../model'
import { displayAddress, relayStatusBadge } from './format'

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

export function PeerDialog({ peer, onClose }: { peer: ObservedPeer; onClose: () => void }) {
  const t = useCopy(networkCopy)
  const dialog = useRef<HTMLDialogElement>(null)
  const backdropDown = useRef(false)
  const titleId = useId()
  const [feedback, setFeedback] = useState<Feedback | null>(null)
  const [copiedField, setCopiedField] = useState<'url' | 'key' | null>(null)

  useLayoutEffect(() => {
    const element = dialog.current!
    element.showModal()
    return () => element.close()
  }, [])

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

  const badge = relayStatusBadge(peer)
  const services = peer.roles.map(role => role === 'stun' ? 'STUN' : t.relayService).join(' · ')

  return <dialog ref={dialog} className="community-dialog" aria-labelledby={titleId}
    onCancel={event => { event.preventDefault(); onClose() }}
    onPointerDown={event => { backdropDown.current = event.target === event.currentTarget }}
    onClick={event => {
      const shouldClose = backdropDown.current && event.target === event.currentTarget
      backdropDown.current = false
      if (shouldClose) onClose()
    }}>
    <div className="community-dialog-body">
      <div className="community-dialog-title">
        <span className="row-icon"><Icon name="globe" size={20} /></span>
        <div>
          <h2 id={titleId}>{displayAddress(peer.relay)}</h2>
          <div className="community-dialog-badges">
            <Badge tone={badge.tone}>{t[badge.key]}</Badge>
            {peer.ip_literal && <span className="ip-pill">IP</span>}
          </div>
        </div>
      </div>

      <dl className="facts community-dialog-facts">
        <dt>{t.relayUrl}</dt><dd><code>{peer.relay}</code></dd>
        <dt>{t.publicNodeKey}</dt><dd><code>{peer.node_key}</code></dd>
        <dt>{t.services}</dt><dd>{services}</dd>
        <dt>{t.advertisedCapacity}</dt>
        <dd>{peer.capacity_mbps === null ? '—' : t.mbpsValue(peer.capacity_mbps)}</dd>
        <dt>{t.reportedVersion}</dt><dd><NodeVersion reported={peer.software_version} view="detail" /></dd>
        {peer.stun.length > 0 && <>
          <dt>{t.stunEndpoints}</dt>
          <dd><div className="community-stun-list">{peer.stun.map(endpoint => <code key={endpoint}>{endpoint}</code>)}</div></dd>
        </>}
        <SelfReportedHints peer={peer} />
        <dt>{t.observedBy}</dt>
        <dd><div className="community-seed-tags">{peer.observed_by.map(alias => <span className="seed-tag" key={alias}>{alias}</span>)}</div></dd>
        <dt>{t.latestAnnouncement}</dt><dd><DateStamp millis={peer.issued_at * 1000} /></dd>
        <dt>{t.descriptorExpires}</dt><dd><DateStamp millis={peer.expires_at * 1000} /></dd>
      </dl>

      <Notice feedback={feedback} />

      <div className="dialog-actions community-dialog-actions">
        <button type="button" className="secondary" onClick={() => { void copy('url', peer.relay) }}>
          <Icon name={copiedField === 'url' ? 'check' : 'copy'} size={16} />{t.copyUrl}
        </button>
        <button type="button" className="secondary" onClick={() => { void copy('key', peer.node_key) }}>
          <Icon name={copiedField === 'key' ? 'check' : 'copy'} size={16} />{t.copyKey}
        </button>
        <button type="button" onClick={onClose}>{t.close}</button>
      </div>
    </div>
  </dialog>
}
