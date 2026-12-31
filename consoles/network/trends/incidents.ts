export const relayIncidents = ['refusals', 'connectionRefusals', 'pools'] as const
export type RelayIncident = typeof relayIncidents[number]

// Keep the node preview and the initial comparison order on the same
// counter. An observed zero is preferable to an unavailable counter.
export function primaryIncident(values: Partial<Record<RelayIncident, number>>): RelayIncident {
  return relayIncidents.find(key => values[key])
    ?? relayIncidents.find(key => values[key] !== undefined) ?? 'refusals'
}
