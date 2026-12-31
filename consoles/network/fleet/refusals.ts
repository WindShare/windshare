import type { ConnectionRefusals } from '../model'

const refusalKinds = ['senders', 'receivers', 'controls', 'public', 'attempt_rate'] as const
export type RefusalCount = { kind: keyof ConnectionRefusals; count: number | null }

// A listener records one reason per rejection. Admission snapshots can
// overlap these events and must never be added to the listener total.
export function rankedRefusals(counts: ConnectionRefusals, includePublic = counts.public !== undefined) {
  const all = refusalKinds
    .filter(kind => kind !== 'public' || includePublic)
    .map(kind => ({ kind, count: counts[kind] ?? null }))
    .sort((a, b) => (b.count ?? -1) - (a.count ?? -1))
  const active = all.filter(r => r.count !== null && r.count > 0)
  const total = all.reduce((sum, item) => sum + (item.count ?? 0), 0)
  return { all, active, total }
}
