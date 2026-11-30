import type { CommunitySnapshot, ObservedPeer } from '../model'

export function displayHost(relay: string): string {
  return relay.replace(/^https:\/\//, '')
}

export function acceptsAnonymousRelay(peer: ObservedPeer): boolean {
  return peer.roles.includes('relay') && peer.public_relay.state === 'enabled' && peer.public_relay.anonymous
}

export function relayStatusBadge(peer: ObservedPeer): {
  tone: 'good' | 'warning' | 'info' | 'neutral'
  key: 'acceptingAnonymous' | 'budgetExhausted' | 'stunOnly' | 'relayUnavailable'
} {
  if (!peer.roles.includes('relay')) return { tone: 'info', key: 'stunOnly' }
  if (peer.public_relay.state === 'enabled' && peer.public_relay.anonymous) {
    return { tone: 'good', key: 'acceptingAnonymous' }
  }
  if (peer.public_relay.state === 'budget_exhausted') {
    return { tone: 'warning', key: 'budgetExhausted' }
  }
  return { tone: 'neutral', key: 'relayUnavailable' }
}

export function summarizeCommunity(snapshot: CommunitySnapshot) {
  let respondingSeeds = 0
  let failedSeeds = 0
  for (const seed of snapshot.seeds) {
    if (seed.status === 'ok') respondingSeeds += 1
    else failedSeeds += 1
  }
  let acceptingRelayCount = 0
  let advertisedMbps = 0
  for (const peer of snapshot.peers) {
    if (acceptsAnonymousRelay(peer)) {
      acceptingRelayCount += 1
      if (peer.capacity_mbps !== null) advertisedMbps += peer.capacity_mbps
    }
  }
  return { respondingSeeds, failedSeeds, acceptingRelayCount, advertisedMbps }
}

export function filterPeersBySeed(peers: ObservedPeer[], seedAlias: string | null): ObservedPeer[] {
  if (!seedAlias) return peers
  return peers.filter(peer => peer.observed_by.includes(seedAlias))
}

export function peerLocationSummary(peer: ObservedPeer): string | null {
  return peer.region ?? peer.zone
}
