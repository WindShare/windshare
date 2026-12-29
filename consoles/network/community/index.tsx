import { useState } from 'react'
import { Icon, type IconName } from '../../ui/Icon'
import { Badge, DateStamp, EmptyState, ReadError } from '../../ui/layout'
import { useCopy, useLocale } from '../../ui/use-locale'
import { networkCopy } from '../locales'
import { NodeVersion } from '../NodeVersion'
import type { CommunitySnapshot, ObservedPeer, SeedObservation } from '../model'
import {
  displayAddress,
  filterPeersBySeed,
  peerLocationSummary,
  relayStatusBadge,
  summarizeCommunity,
  type CommunitySummary,
} from './format'
import { PeerDialog } from './PeerDialog'
import type { CommunityResource } from './use-community'
import './community.css'

const MAX_VISIBLE_SEED_TAGS = 3

function CommunityOverview({ snapshot, summary }: {
  snapshot: CommunitySnapshot
  summary: CommunitySummary
}) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const metrics: { icon: IconName; label: string; value: string }[] = [
    { icon: 'globe', label: t.observedPeers, value: snapshot.peers.length.toLocaleString(locale) },
    { icon: 'server', label: t.acceptingRelayPeers, value: summary.acceptingRelayCount.toLocaleString(locale) },
    {
      icon: 'network',
      label: t.respondingSeeds,
      value: `${summary.respondingSeeds.toLocaleString(locale)} / ${snapshot.seeds.length.toLocaleString(locale)}`,
    },
  ]
  return <dl className="panel node-overview">{metrics.map(metric => <div key={metric.icon}>
    <dt><span className="metric-icon"><Icon name={metric.icon} /></span>{metric.label}</dt>
    <dd>{metric.value}</dd>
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
        if (seed.status !== 'ok') {
          const statusLabel = seed.status === 'unreachable' ? t.seedUnreachable : t.seedInvalid
          return <span key={seed.alias} className="seed-chip degraded" role="status">
            <span className="seed-dot degraded" aria-hidden="true" />
            <span>{seed.alias}</span>
            <span className="seed-chip-count">{statusLabel}</span>
          </span>
        }
        const active = selectedSeed === seed.alias
        const hasRejected = seed.rejected_count > 0
        const classes = ['seed-chip']
        if (active) classes.push('active')
        return <button key={seed.alias} type="button" className={classes.join(' ')}
          aria-pressed={active} onClick={() => onSelect(active ? null : seed.alias)}>
          <span className={hasRejected ? 'seed-dot degraded' : 'seed-dot ok'} aria-hidden="true" />
          <span>{seed.alias}</span>
          <span className="seed-chip-count">
            {seed.valid_count.toLocaleString(locale)}
            {hasRejected && ` · ${t.seedRejected(seed.rejected_count)}`}
          </span>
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

function CommunityTable({ peers, selectedSeed, onInspect }: {
  peers: ObservedPeer[]
  selectedSeed: string | null
  onInspect: (peer: ObservedPeer) => void
}) {
  const t = useCopy(networkCopy)
  const crossSeed = selectedSeed !== null && peers.some(peer => peer.observed_by.length > 1)
  return <div className="table-wrap panel" role="region" aria-labelledby="community-heading" tabIndex={0}>
    {crossSeed && <p className="community-announcement-scope" role="status">{t.announcementScope}</p>}
    <table className="nodes-table"><caption className="sr-only">{t.communityTable}</caption>
      <thead><tr>
        <th scope="col">{t.communityPeer}</th>
        <th scope="col">{t.publicRelay}</th>
        <th scope="col">{t.advertisedCapacity}</th>
        <th scope="col" className="community-version-column">{t.reportedVersion}</th>
        <th scope="col">{t.observedBy}</th>
        <th scope="col">{t.descriptorExpires}</th>
      </tr></thead>
      <tbody>{peers.map(peer => {
        const badge = relayStatusBadge(peer)
        const location = peerLocationSummary(peer)
        const hasStunWithRelay = peer.roles.includes('relay') && peer.roles.includes('stun')
        return <tr key={peer.node_key}>
          <th scope="row">
            <button type="button" className="community-peer-trigger" onClick={() => onInspect(peer)}>
              <span className="row-icon"><Icon name="globe" size={19} /></span>
              <span className="community-peer-name">
                <span className="community-peer-host">
                  <span>{displayAddress(peer.relay)}</span>
                  {peer.ip_literal && <span className="ip-pill">IP</span>}
                </span>
                <small>
                  <span>{location ? `${location} · ` : ''}<code>{peer.node_key.slice(0, 8)}</code></span>
                  {peer.software_version && <span className="community-card-version">
                    {t.reportedVersion} <code>{peer.software_version}</code>
                  </span>}
                </small>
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
          <td className="community-version-column"><div><NodeVersion reported={peer.software_version} view="list" /></div></td>
          <td data-label={t.observedBy}><PeerObservers aliases={peer.observed_by} /></td>
          <td data-label={t.descriptorExpires}><DateStamp millis={peer.expires_at * 1000} /></td>
        </tr>
      })}</tbody>
    </table>
  </div>
}

function CommunityEmpty({ snapshot, summary, selectedSeed, busy, onResetFilter, onResample }: {
  snapshot: CommunitySnapshot
  summary: CommunitySummary
  selectedSeed: string | null
  busy: boolean
  onResetFilter: () => void
  onResample: () => void
}) {
  const t = useCopy(networkCopy)
  if (snapshot.seeds.length === 0) {
    return <div className="panel community-empty"><EmptyState icon="globe" title={t.noActiveSeeds}>
      <a className="button" href="#nodes"><Icon name="server" size={17} />{t.manageOfficialNodes}</a>
    </EmptyState></div>
  }
  if (selectedSeed !== null) {
    return <div className="panel community-empty"><EmptyState icon="globe" title={t.noPeersForSeed}>
      <button type="button" className="secondary" onClick={onResetFilter}>{t.showAllSeeds}</button>
    </EmptyState></div>
  }
  if (summary.respondingSeeds === 0) {
    return <div className="panel community-empty"><EmptyState icon="alert" title={t.noRespondingSeeds}>
      <button type="button" disabled={busy} onClick={onResample}>
        <Icon name={busy ? 'loader' : 'refresh'} size={17} />{t.resample}
      </button>
    </EmptyState></div>
  }
  return <div className="panel community-empty"><EmptyState icon="globe" title={t.noCommunityPeers}>
    <button type="button" className="secondary" disabled={busy} onClick={onResample}>
      <Icon name={busy ? 'loader' : 'refresh'} size={17} />{t.resample}
    </button>
  </EmptyState></div>
}

export function Community({ resource }: { resource: CommunityResource }) {
  const t = useCopy(networkCopy)
  const { snapshot, busy, error, reload } = resource
  const [selectedSeed, setSelectedSeed] = useState<string | null>(null)
  const [seenSnapshot, setSeenSnapshot] = useState<CommunitySnapshot | undefined>(snapshot)
  const [inspected, setInspected] = useState<ObservedPeer | null>(null)

  if (snapshot !== seenSnapshot) {
    setSeenSnapshot(snapshot)
    if (selectedSeed !== null
      && (!snapshot || !snapshot.seeds.some(seed => seed.alias === selectedSeed && seed.status === 'ok'))) {
      setSelectedSeed(null)
    }
    if (inspected !== null) {
      setInspected(snapshot?.peers.find(peer => peer.node_key === inspected.node_key) ?? null)
    }
  }

  const summary = snapshot ? summarizeCommunity(snapshot) : null
  const visiblePeers = snapshot ? filterPeersBySeed(snapshot.peers, selectedSeed) : []

  return <div className="view">
    <div className="page-title">
      <h1 id="community-heading">{t.communityNodes}</h1>
    </div>

    <div className="actions">
      <Badge tone="info">{t.communityReadOnly}</Badge>
      {snapshot && <Badge>{t.sampledAt} · <DateStamp millis={snapshot.sampled_at * 1000} seconds /></Badge>}
      {snapshot && snapshot.total_seed_count > snapshot.seeds.length &&
        <Badge>{t.sampledSeedSubset(snapshot.seeds.length, snapshot.total_seed_count)}</Badge>}
      {summary && summary.failedSeeds > 0 &&
        <Badge tone="warning">{t.seedsFailedBadge(summary.failedSeeds)}</Badge>}
      {summary && summary.rejectedDescriptors > 0 &&
        <Badge tone="warning">{t.rejectedSamplesBadge(summary.rejectedDescriptors)}</Badge>}
    </div>

    <ReadError error={error} retry={() => { void reload() }} />

    {!snapshot && busy && <div className="panel padded">
      <p className="resource-loading" role="status"><Icon name="loader" />{t.samplingCommunity}</p>
    </div>}

    {snapshot && summary && (snapshot.seeds.length === 0
      ? <CommunityEmpty snapshot={snapshot} summary={summary} selectedSeed={null} busy={busy}
        onResetFilter={() => setSelectedSeed(null)} onResample={() => { void reload() }} />
      : <>
        <CommunityOverview snapshot={snapshot} summary={summary} />
        <SeedFilterBar seeds={snapshot.seeds} totalPeers={snapshot.peers.length}
          selectedSeed={selectedSeed} onSelect={setSelectedSeed} />
        {visiblePeers.length > 0
          ? <CommunityTable peers={visiblePeers} selectedSeed={selectedSeed} onInspect={setInspected} />
          : <CommunityEmpty snapshot={snapshot} summary={summary} selectedSeed={selectedSeed} busy={busy}
            onResetFilter={() => setSelectedSeed(null)} onResample={() => { void reload() }} />}
      </>)}

    {inspected && <PeerDialog key={inspected.node_key} peer={inspected} onClose={() => setInspected(null)} />}
  </div>
}
