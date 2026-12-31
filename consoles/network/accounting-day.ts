import type { DailyRelayUsage } from './trends/model'

export const DAY_MS = 86_400_000
const DAY_SECONDS = DAY_MS / 1000

// Missing days are omitted by the accounting projection. Use the authority's
// clock so an older row never appears as today on either side of midnight.
export function dailyUsageAt(days: DailyRelayUsage[] | null, sampledAt: number) {
  const day = Math.floor(sampledAt / DAY_SECONDS)
  return { day, usage: days?.find(row => row.day === day) }
}

export function utcDate(day: number) {
  return new Date(day * DAY_MS).toISOString().slice(0, 10)
}
