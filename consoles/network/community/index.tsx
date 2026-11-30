import { useEffect, useRef, useState } from 'react'
import { useResource } from '../../ui/activity'
import { Icon, type IconName } from '../../ui/Icon'
import { Badge, DateStamp, EmptyState, ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { networkCopy } from '../locales'
import type { CommunitySnapshot, ObservedPeer, SeedObservation } from '../model'
import {
  displayHost,
  filterPeersBySeed,
  peerLocationSummary,
  relayStatusBadge,
  summarizeCommunity,
} from './format'
import { PeerDialog } from './PeerDialog'
import './community.css'

const MAX_VISIBLE_SEED_TAGS = 3

function CommunityOverview({ snapshot }: { snapshot: CommunitySnapshot }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const summary = summarizeCommunity(snapshot)
  const metrics: { icon: IconName; label: string; value: string; detail?: string }[] = [
    { icon: 'globe', label: t.observedPeers, value: snapshot.peers.length.toLocaleString(locale) },
    {
      icon: 'server',
      label: t.acceptingRelayPeers,
      value: summary.acceptingRelayCount.toLocaleString(locale),
      detail: summary.advertisedMbps > 0 ? t.advertisedTotalMbps(summary.advertisedMbps) : undefined,
    },
    {
      icon: 'network',
      label: t.respondingSeeds,
      value: `${summary.respondingSeeds.toLocaleString(locale)} / ${snapshot.seeds.length.toLocaleString(locale)}`,
    },
  ]
  return <dl className="panel node-overview">{metrics.map(metric => <div key={metric.icon}>
    <dt><span className="metric-icon"><Icon name={metric.icon} /></span>{metric.label}</dt>
    <dd>{metric.value}{metric.detail && <small>{metric.detail}</small>}</dd>
  </div>)}</dl>
}

function SeedFilterBar({ seeds, totalPeers, selectedSeed, onSelect }: {
  seeds: SeedObservation[]
  totalPeers: number
  selectedSeed: string | null
  onSelect: (alias: string | null) => void
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  if (seeds.length === 0) return null
  return <section className="panel community-seeds" aria-label={t.sampledSeeds}>
    <div className="community-seeds-head"><h2>{t.sampledSeeds}</h2></div>
    <div className="seed-filter-list" role="group" aria-label={t.sampledSeeds}>
      <button type="button" className={selectedSeed === null ? 'seed-chip active' : 'seed-chip'}
        aria-pressed={selectedSeed === null} onClick={() => onSelect(null)}>
        <span>{t.allSeeds}</span>
        <span className="seed-chip-count">{totalPeers.toLocaleString(locale)}</span>
      </button>
      {seeds.map(seed => {
        const active = selectedSeed === seed.alias
        const ok = seed.status === 'ok'
        const statusLabel = seed.status === 'unreachable' ? t.seedUnreachable : t.seedInvalid
        const classes = ['seed-chip']
        if (active) classes.push('active')
        if (!ok) classes.push('degraded')
        return <button key={seed.alias} type="button"
          className={classes.join(' ')}
          aria-pressed={active} onClick={() => onSelect(active ? null : seed.alias)}>
          <span className={ok ? 'seed-dot ok' : 'seed-dot degraded'} aria-hidden="true" />
          <span>{seed.alias}</span>
          <span className="seed-chip-count">{ok ? seed.valid_count.toLocaleString(locale) : statusLabel}</span>
        </button>
      })}
    </div>
  </section>
}

function PeerObservers({ aliases }: { aliases: string[] }) {
  const visible = aliases.slice(0, MAX_VISIBLE_SEED_TAGS)
  const extra = aliases.length - visible.length
  return <div className="community-seed-tags">
    {visible.map(alias => <span className="seed-tag" key={alias}>{alias}</span>)}
    {extra > 0 && <span className="seed-tag muted">+{extra}</span>}
  </div>
}

function CommunityTable({ peers, onInspect }: { peers: ObservedPeer[]; onInspect: (peer: ObservedPeer) => void }) {
  const t = useCopy(networkCopy)
  return <div className="table-wrap panel" role="region" aria-labelledby="community-heading" tabIndex={0}>
    <table className="nodes-table community-table"><caption className="sr-only">{t.communityTable}</caption>
      <thead><tr>{[t.communityPeer, t.publicRelay, t.advertisedCapacity, t.observedBy, t.descriptorExpires].map(title =>
        <th scope="col" key={title}>{title}</th>,
      )}</tr></thead>
      <tbody>{peers.map(peer => {
        const badge = relayStatusBadge(peer)
        const location = peerLocationSummary(peer)
        const hasStunWithRelay = peer.roles.includes('relay') && peer.roles.includes('stun')
        return <tr key={peer.relay}>
          <th scope="row">
            <button type="button" className="community-peer-trigger" onClick={() => onInspect(peer)}>
              <span className="row-icon"><Icon name="globe" size={19} /></span>
              <span className="community-peer-name">
                <span className="community-peer-host">
                  <span>{displayHost(peer.relay)}</span>
                  {peer.ip_literal && <span className="ip-pill">IP</span>}
                </span>
                <small>{location ? `${location} · ` : ''}<code>{peer.node_key.slice(0, 8)}</code></small>
              </span>
            </button>
          </th>
          <td data-label={t.publicRelay}><div>
            <Badge tone={badge.tone}>{t[badge.key]}</Badge>
            {hasStunWithRelay && <small>+ STUN</small>}
          </div></td>
          <td data-label={t.advertisedCapacity}>
            <div className="community-capacity">{peer.capacity_mbps === null ? '—' : t.mbpsValue(peer.capacity_mbps)}</div>
          </td>
          <td data-label={t.observedBy}><PeerObservers aliases={peer.observed_by} /></td>
          <td data-label={t.descriptorExpires}><DateStamp millis={peer.expires_at * 1000} /></td>
        </tr>
      })}</tbody>
    </table>
  </div>
}

function CommunityEmpty({ snapshot, selectedSeed, busy, onResetFilter, onResample }: {
  snapshot: CommunitySnapshot
  selectedSeed: string | null
  busy: boolean
  onResetFilter: () => void
  onResample: () => void
}) {
  const t = useCopy(networkCopy)
  const { respondingSeeds } = summarizeCommunity(snapshot)
  if (snapshot.seeds.length === 0) {
    return <div className="panel"><EmptyState icon="globe" title={t.noActiveSeeds}>
      <a className="button" href="#nodes"><Icon name="server" size={17} />{t.manageOfficialNodes}</a>
    </EmptyState></div>
  }
  if (selectedSeed !== null) {
    return <div className="panel"><EmptyState icon="globe" title={t.noPeersForSeed}>
      <button type="button" className="secondary" onClick={onResetFilter}>{t.showAllSeeds}</button>
    </EmptyState></div>
  }
  if (respondingSeeds === 0) {
    return <div className="panel"><EmptyState icon="alert" title={t.noRespondingSeeds}>
      <button type="button" disabled={busy} onClick={onResample}>
        <Icon name={busy ? 'loader' : 'refresh'} size={17} />{t.resample}
      </button>
    </EmptyState></div>
  }
  return <div className="panel"><EmptyState icon="globe" title={t.noCommunityPeers}>
    <button type="button" className="secondary" disabled={busy} onClick={onResample}>
      <Icon name={busy ? 'loader' : 'refresh'} size={17} />{t.resample}
    </button>
  </EmptyState></div>
}

export function Community({ api, revision }: { api: AuthorityClient; revision: number }) {
  const t = useCopy(networkCopy)
  const resource = useResource(api.community)
  const snapshot = resource.value
  const [selectedSeed, setSelectedSeed] = useState<string | null>(null)
  const [inspected, setInspected] = useState<ObservedPeer | null>(null)
  const lastRevision = useRef(revision)
  const reload = resource.reload

  useEffect(() => {
    if (revision !== lastRevision.current) {
      lastRevision.current = revision
      void reload()
    }
  }, [revision, reload])

  const activeSeed = snapshot && selectedSeed && snapshot.seeds.some(seed => seed.alias === selectedSeed)
    ? selectedSeed : null
  const visiblePeers = snapshot ? filterPeersBySeed(snapshot.peers, activeSeed) : []
  const summary = snapshot ? summarizeCommunity(snapshot) : null

  return <div className="view">
    <div className="page-title">
      <h1 id="community-heading">{t.communityNodes}</h1>
      <button type="button" className="community-resample" disabled={resource.busy} onClick={() => { void reload() }}>
        <Icon name={resource.busy ? 'loader' : 'refresh'} size={18} />
        {resource.busy ? t.refreshing : t.resample}
      </button>
    </div>

    <div className="actions">
      <Badge tone="info">{t.communityReadOnly}</Badge>
      {snapshot && <Badge>{t.sampledAt} · <DateStamp millis={snapshot.sampled_at * 1000} /></Badge>}
      {snapshot && snapshot.total_seed_count > snapshot.seeds.length &&
        <Badge>{t.sampledSeedSubset(snapshot.seeds.length, snapshot.total_seed_count)}</Badge>}
      {summary && summary.failedSeeds > 0 &&
        <Badge tone="warning">{t.seedsFailedBadge(summary.failedSeeds)}</Badge>}
    </div>

    <ReadError error={resource.error} retry={resource.retry} />

    {!snapshot && resource.busy && <div className="panel padded">
      <p className="resource-loading" role="status"><Icon name="loader" />{t.samplingCommunity}</p>
    </div>}

    {snapshot && <>
      <CommunityOverview snapshot={snapshot} />
      <SeedFilterBar seeds={snapshot.seeds} totalPeers={snapshot.peers.length}
        selectedSeed={activeSeed} onSelect={setSelectedSeed} />
      {visiblePeers.length > 0
        ? <CommunityTable peers={visiblePeers} onInspect={setInspected} />
        : <CommunityEmpty snapshot={snapshot} selectedSeed={activeSeed} busy={resource.busy}
          onResetFilter={() => setSelectedSeed(null)} onResample={() => { void reload() }} />}
    </>}

    <PeerDialog peer={inspected} onClose={() => setInspected(null)} />
  </div>
}
