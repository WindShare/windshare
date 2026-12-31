export const relayIncidents = ['refusals', 'connectionRefusals', 'pools'] as const
export const incidentKeys = ['errors', 'limited', ...relayIncidents] as const
export type Incident = typeof incidentKeys[number]
type RelayIncident = typeof relayIncidents[number]

// Keep the node preview and the initial comparison order on the same
// counter. An observed zero is preferable to an unavailable counter.
export function primaryIncident(values: Partial<Record<RelayIncident, number>>): RelayIncident {
  return relayIncidents.find(key => values[key])
    ?? relayIncidents.find(key => values[key] !== undefined) ?? 'refusals'
}
