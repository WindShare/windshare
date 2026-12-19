export const DAY_MS = 86_400_000

export function utcDate(day: number) {
  return new Date(day * DAY_MS).toISOString().slice(0, 10)
}
