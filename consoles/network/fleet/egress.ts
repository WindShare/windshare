import { BITS_PER_MEGABIT } from './health.ts'

const MEGABITS_PER_GIGABIT = 1_000
const RATE_SIGNIFICANT_DIGITS = 3
const MIN_VISIBLE_RATE = 0.01
export const MIN_VISIBLE_BPS = MIN_VISIBLE_RATE * BITS_PER_MEGABIT

export function formatRate(value: number, locale: string) {
  // Small control frames must remain distinguishable from a fully idle relay.
  if (value > 0 && value < MIN_VISIBLE_RATE) return '<' + MIN_VISIBLE_RATE.toLocaleString(locale)
  return Number(value.toPrecision(RATE_SIGNIFICANT_DIGITS)).toLocaleString(locale)
}

export function fleetRate(bps: number, locale: string) {
  const mbps = bps / BITS_PER_MEGABIT
  const gigabits = mbps >= MEGABITS_PER_GIGABIT
  const value = gigabits ? mbps / MEGABITS_PER_GIGABIT : mbps
  return { value: formatRate(value, locale), unit: gigabits ? 'Gbps' : 'Mbps' }
}
