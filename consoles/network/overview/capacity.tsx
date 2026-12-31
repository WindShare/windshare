import { useMemo, useState } from 'react'
import { Icon } from '../../ui/Icon'
import { useLocale } from '../../ui/use-locale'
import type { AuthorityClient } from '../api'
import { BITS_PER_MEGABIT, servesRelay } from '../fleet/health'
import { MissingMetric } from '../fleet/metrics'
import { networkCopy } from '../locales'
import type { NodeDetails } from '../model'
import { NodeHistoryDialog } from '../trends'
import { trendFormat } from '../trends/format'
import type { CapacityLeader, HistoryTarget } from '../trends/model'
import type { HistoryData } from '../trends/use-history'
import './capacity.css'

type Selection = HistoryTarget & CapacityLeader['peak']

export function NodeCapacity({ data, api, nodes }: { data: HistoryData; api: AuthorityClient; nodes: NodeDetails[] }) {
  const { locale } = useLocale()
  const t = networkCopy[locale]
  const format = useMemo(() => trendFormat(locale, 'hours'), [locale])
  const [selected, inspect] = useState<Selection>()
  const { capacity, summary } = data
  if (!capacity && !selected && summary.values.sessions === undefined && !nodes.some(servesRelay)) return null
  const partial = capacity?.partial || summary.coverage === 'partial'

  return <section className="node-capacity" aria-label={t.nodeCapacity}>
    <div className="capacity-heading">
      <h2>{t.nodeCapacity}</h2>
      {!capacity ? <small>{t.noSample}</small> : partial && <small>{t.incompleteHistory}</small>}
    </div>
    {capacity && <>
      <span className="capacity-label">{t.peakUtilization}</span>
      <span className="capacity-label">{t.egressAtPeak}</span>
      <span className="capacity-label" title={t.nodeHighLoad}>{t.highLoad}</span>
    </>}
    {capacity?.leaders.map(({ node_key: id, alias, peak, high_load_seconds: high }) => {
      const current = nodes.find(node => node.spec.node_key === id)
      const name = alias ?? current?.spec.alias
      const ratio = peak.bps / BITS_PER_MEGABIT / peak.capacity_mbps
      const hour = format.peak(peak) + ' UTC'
      return <button key={id} type="button" className="quiet" aria-haspopup="dialog"
        onClick={() => inspect({ id, alias: name, enrolled: !!current, ...peak })}>
        <strong className="capacity-name" title={id}>{name ?? id.slice(0, 10) + '…'}</strong>
        <span className="capacity-hour">{hour}</span>
        <span className="capacity-peak" title={hour}>
          <svg aria-hidden="true"><rect width={Math.min(ratio, 1) * 100 + '%'} height="100%" /></svg>
          <span className="sr-only">{t.peakUtilization}</span>
          <strong>{format.utilization(peak.bps, peak.capacity_mbps)}</strong>
        </span>
        <span className="capacity-rate"><span>{t.peakWindows[peak.window]}</span> {format.capacityRate(peak.bps, peak.capacity_mbps)}</span>
        <span className="capacity-duration" title={t.nodeHighLoad}>
          <span className="sr-only">{t.highLoad} </span>
          {high === null ? <MissingMetric label={t.noInterval} /> : format.value('high', high)}
        </span>
        <Icon name="right" size={15} />
      </button>
    })}
    {selected && <NodeHistoryDialog api={api} range="hours" relay={selected} initialGroup="bandwidth" close={() => inspect(undefined)}>
      <small>{t.peakUtilization} · {format.time(selected)} UTC · {t.peakWindows[selected.window]}{' '}
        {format.value('egress', selected.bps, selected.capacity_mbps)}</small>
    </NodeHistoryDialog>}
  </section>
}
