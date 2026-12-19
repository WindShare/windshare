import type { TURNTraceStage } from './diagnostics'
import { encodeBase64Url } from '../crypto/bytes'
import { decodeTURNGrants, encodeTURNDemand, MAX_TURN_PATHS, type TURNGrant, type TURNGrants, type TURNMode } from '../protocol/turn-control'
import { createPeerPathIdentityValue, equalDiagnosticIdentities, type PeerPathIdentity } from '../session/identities'
import { PeerSlotPool, type PeerSlotLease, type PeerAttemptOrdinal } from '../session/peer-slots/slots'
import type { ReceiverSessionRuntime } from '../session/runtime'
import type { PeerAttemptHandle } from './peer-set/contract'
import type { PeerAdmittedLane } from './peer-failure'
import { canRecover, TURNDeliveryPressure, type TURNContentDemand, type TURNNeed } from './turn-demand'
import { ReceivedTURNGrant, TURNRequestPlan, type FullRequest, type Retry } from './turn-requests'

const BACKOFF_MS = [2000, 10_000, 30_000] as const
const RESPONSE_MS = 8000
const SETTLING_MS = 2000

interface Request { mode: TURNMode; owner: Service | FullRequest; until: number; cancel: AbortController }
interface Leg {
  slot?: PeerSlotLease
  identity?: PeerPathIdentity
  handle?: PeerAttemptHandle
  lane?: PeerAdmittedLane
  grantId?: string
  detachedDuringAdmission?: PeerAdmittedLane
  awaitingDelivery?: boolean
  refresh: number
}
interface Service extends Retry {
  readonly id: string
  readonly role: TURNGrant['role']
  recheck: number
  grant?: ReceivedTURNGrant
  current: Leg
  replacement?: Leg
  work?: Promise<void>
}
interface Options {
  session: Pick<ReceiverSessionRuntime, 'subscribeTURNControls' | 'sendTURNControl' | 'availableLaneIds' | 'laneEpoch' | 'retireLaneIfCovered'>
  slots: PeerSlotPool
  now(): number
  demand(): TURNContentDemand
  identity(): Uint8Array
  hasDelivered(lane: PeerAdmittedLane): boolean
  start(grant: TURNGrant, identity: PeerPathIdentity, ordinal: PeerAttemptOrdinal): PeerAttemptHandle
  release(lane: PeerAdmittedLane, retirement?: Promise<void>): Promise<void>
  trace?(
    stage: TURNTraceStage,
    detail: { parallelRecheckMs?: number; fallbackRecheckMs?: number; serviceId?: string; grantId?: string; status?: string; mode?: string; reason?: 'owner_closed' | 'lane_lost' },
    path?: PeerPathIdentity,
    lane?: PeerAdmittedLane,
  ): void
}

function sameLane(a: PeerAdmittedLane | undefined, b: PeerAdmittedLane): boolean {
  return a?.laneId === b.laneId && a.laneEpoch === b.laneEpoch
}

function closeSlot(leg: Leg): void {
  leg.slot?.close()
  delete leg.slot
  delete leg.identity
}

export class TURNPaths {
  readonly #options: Options
  #services = new Map<string, Service>()
  readonly #identities = new Map<number, PeerPathIdentity>()
  readonly #requests = new Map<bigint, Request>()
  readonly #pressure = new TURNDeliveryPressure()
  #unsubscribe: (() => void) | undefined
  #next = 0n
  #plan = new TURNRequestPlan()
  #disabled = false
  #resetting: Promise<void> | undefined
  settlingUntil = 0

  constructor(options: Options) { this.#options = options }

  owns(path: PeerPathIdentity): boolean {
    return [...this.#services.values()].some((s) =>
      [s.current, s.replacement].some((l) => l?.identity && equalDiagnosticIdentities(l.identity, path)),
    )
  }

  step(demand: TURNContentDemand): void {
    if (this.#disabled || this.#resetting) return
    const now = this.#options.now()
    for (const [id, request] of this.#requests) {
      if (now < request.until) continue
      this.#requests.delete(id)
      request.cancel.abort()
      this.#retry(request.owner)
    }
    this.#observeDeliveries()
    const need = this.#pressure.evaluate(now, demand)
    const mode = this.#plan.next(need, now)
    if ((!mode && !this.#services.size) || !this.#options.session.availableLaneIds().length) return
    // Detached services claim open places first. Discovery can still run
    // alongside live renewals, which have a predecessor to protect.
    for (const service of this.#services.values()) {
      if (!service.current.slot) this.#maintain(service, now, need)
    }
    if (mode && this.#hasRoom()) this.#considerFull(mode, now)
    for (const service of this.#services.values()) {
      if (service.current.slot) this.#maintain(service, now, need)
    }
  }

  #maintain(service: Service, now: number, need: TURNNeed): void {
    if (service.work) return
    const leg = service.current
    if (leg.lane) {
      if (now < leg.refresh) return
      // A lane can become unavailable before its detach callback. It no longer
      // qualifies for renewal, but may still have a useful replacement.
      if (!canRecover(need, service.role) && !this.#available(leg.lane)) return
    } else if (!this.#canAttach(service, now, need)) return

    if (!need.networkWork || now < service.recheck || now < service.due) return
    const grant = service.grant?.at(now)
    delete service.grant
    if (grant) this.#connectService(service, grant, now)
    else this.#request(service)
  }

  #canAttach(service: Service, now: number, need: TURNNeed): boolean {
    if (now < service.recheck) {
      this.#releaseCoolingService(service)
      return false
    }
    if (!canRecover(need, service.role)) {
      if (service.role === 'fallback') closeSlot(service.current)
      return false
    }
    return !!service.current.slot || (this.#hasRoom() && !this.#pendingFull())
  }

  #pendingFull(): boolean {
    return [...this.#requests.values()].some(({ owner }) => !('id' in owner))
  }

  #observeDeliveries(): void {
    for (const service of this.#services.values()) {
      const leg = service.current
      if (leg.awaitingDelivery && leg.lane && this.#options.hasDelivered(leg.lane)) {
        delete leg.awaitingDelivery
        service.failures = service.due = 0
      }
    }
  }

  #considerFull(mode: TURNMode, now: number): void {
    if ([...this.#requests.values()].some(({ owner }) => !('id' in owner) || !owner.current.slot)) return
    this.#request(this.#plan.begin(mode, now))
  }

  #request(owner: Service | FullRequest): void {
    const service = 'id' in owner ? owner : undefined
    const mode = 'mode' in owner ? owner.mode : 'all'
    if ([...this.#requests.values()].some((r) => r.owner === owner)) return
    this.#unsubscribe ??= this.#options.session.subscribeTURNControls((body) => this.#accept(body))
    const id = ++this.#next
    const cancel = new AbortController()
    this.#requests.set(id, { mode, owner, until: this.#options.now() + RESPONSE_MS, cancel })
    this.#options.trace?.(service ? 'turn_refresh_requested' : 'turn_demand_sent', {
      mode, ...(service && { serviceId: service.id }), ...(service?.current.grantId && { grantId: service.current.grantId }),
    }, service?.current.identity, service?.current.lane)
    if (!this.#requests.has(id)) return
    void this.#options.session.sendTURNControl(encodeTURNDemand({
      requestId: id, mode, serviceIds: service ? [service.id] : [],
    }), { signal: cancel.signal }).catch(() => {
      if (this.#requests.delete(id)) this.#retry(owner)
    })
  }

  #accept(body: Uint8Array): void {
    const grants = decodeTURNGrants(body)
    const request = this.#requests.get(grants.requestId)
    if (!request) return
    this.#requests.delete(grants.requestId)
    const activation = this.#services
    const owner = request.owner
    const service = 'id' in owner ? owner : undefined
    const targetedGrant = service && grants.grants.find((grant) => grant.serviceId === service.id)
    this.#traceResponse(grants, request, service, targetedGrant)
    // A trace callback can synchronously end this activation.
    if (this.#services !== activation) return
    this.#applyResponse(grants, owner, targetedGrant)
  }

  #traceResponse(grants: TURNGrants, request: Request, service?: Service, targetedGrant?: TURNGrant): void {
    this.#options.trace?.('turn_grants_received', {
      status: grants.status, mode: request.mode,
      ...(grants.recheck.parallelMs > 0n && { parallelRecheckMs: Number(grants.recheck.parallelMs) }),
      ...(grants.recheck.fallbackMs > 0n && { fallbackRecheckMs: Number(grants.recheck.fallbackMs) }),
      ...(service && { serviceId: service.id }),
      ...(targetedGrant && { grantId: encodeBase64Url(targetedGrant.grantId) }),
    }, service?.current.identity, service?.current.lane)
  }

  #applyResponse(grants: TURNGrants, owner: Service | FullRequest, targetedGrant?: TURNGrant): void {
    if (grants.status === 'unconfigured') {
      this.#disabled = true
      this.#abortRequests()
      return
    }
    const now = this.#options.now()
    // An asynchronous reply may race a route change between throughput ticks.
    const need = grants.grants.length && this.#options.session.availableLaneIds().length
      ? this.#pressure.evaluate(now, this.#options.demand()) : undefined
    if ('id' in owner) {
      if (targetedGrant) this.#storeGrant(owner, targetedGrant, now, need)
      else this.#deferService(owner, grants)
      return
    }
    this.#plan.observe(owner.mode, now, grants.recheck)
    if (grants.status === 'retry_later') {
      this.#retry(owner)
      return
    }
    this.#admitNewServices(this.#services, grants.grants, now, need)
    if (grants.status === 'partial_retryable') this.#retry(owner)
    else owner.complete = true
  }

  #storeGrant(service: Service, grant: TURNGrant, now: number, need: TURNNeed | undefined): void {
    service.recheck = 0
    service.grant = new ReceivedTURNGrant(grant, now)
    if (need) this.#maintain(service, now, need)
    if (service.grant) this.#options.trace?.('turn_grant_deferred', {
      serviceId: service.id, grantId: encodeBase64Url(grant.grantId), mode: need?.recovery ?? 'none',
    })
  }

  #deferService(service: Service, grants: TURNGrants): void {
    const delay = Math.max(Number(grants.recheck.parallelMs), Number(grants.recheck.fallbackMs))
    if (delay === 0) {
      this.#retry(service)
      return
    }
    // A detached fallback can lose its outstanding claim before it owns
    // a slot. Extending the same cooldown must not restart discovery.
    if (!service.current.slot && service.recheck === 0) this.#plan.backfill()
    service.recheck = this.#options.now() + delay
    this.#releaseCoolingService(service)
  }

  #admitNewServices(activation: Map<string, Service>, grants: readonly TURNGrant[], now: number, need: TURNNeed | undefined): void {
    for (const grant of grants) {
      if (this.#services !== activation) return
      if (this.#services.has(grant.serviceId)) continue
      if (!this.#hasRoom()) break
      const service: Service = { id: grant.serviceId, role: grant.role, recheck: 0, current: { refresh: Infinity }, failures: 0, due: 0 }
      this.#services.set(service.id, service)
      this.#storeGrant(service, grant, now, need)
    }
  }

  #releaseCoolingService(service: Service): void {
    if (!service.current.slot || service.current.lane || service.work || this.#options.now() >= service.recheck) return
    closeSlot(service.current)
    this.#plan.backfill()
  }

  #hasRoom(): boolean {
    let occupied = 0, claiming = 0
    for (const service of this.#services.values()) {
      if (service.current.slot || service.work) occupied++
    }
    for (const { owner } of this.#requests.values()) {
      if ('id' in owner && !owner.current.slot && !owner.work) claiming++
    }
    return occupied + claiming < MAX_TURN_PATHS && this.#options.slots.available > claiming
  }

  #exhausted(service: Service): boolean {
    return service.due === Infinity && !service.work &&
      (!service.current.lane || !this.#available(service.current.lane))
  }

  #connectService(service: Service, grant: TURNGrant, now: number): void {
    let finish!: () => void
    // Both starting a peer and withdrawing the previous lane can synchronously end the activation.
    service.work = new Promise<void>(resolve => { finish = resolve })
    void this.#connect(service, grant, now).catch(() => this.#retry(service)).finally(() => {
      delete service.work
      if (this.#services.get(service.id) === service && this.#exhausted(service)) closeSlot(service.current)
      finish()
    })
  }

  #available(lane: PeerAdmittedLane): boolean {
    return this.#options.session.availableLaneIds().includes(lane.laneId) &&
      this.#options.session.laneEpoch(lane.laneId) === lane.laneEpoch
  }

  async #connect(service: Service, grant: TURNGrant, now: number): Promise<void> {
    const old = service.current
    const predecessor = old.lane
    // Waiting for the previous lane to drain must not extend the issuer's deadline.
    const refresh = grant.renewAfterMs === 0n ? Infinity : now + Number(grant.renewAfterMs)
    const retirement = predecessor && this.#options.session.retireLaneIfCovered(predecessor)
    const leg: Leg = predecessor && !retirement ? { refresh: Infinity } : old
    if (leg !== old) service.replacement = leg
    else if (predecessor) await this.#releaseLane(service, old, predecessor, retirement)
    if (this.#services.get(service.id) !== service) return

    try {
      const slot = leg.slot ?? this.#options.slots.tryAcquire()
      if (!slot) {
        this.#retry(service)
        return
      }
      leg.slot = slot
      const ordinal = slot.next()
      const identity = this.#identities.get(ordinal.peerSlot) ?? createPeerPathIdentityValue(this.#options.identity())
      this.#identities.set(ordinal.peerSlot, identity)
      leg.identity = identity
      leg.refresh = refresh
      leg.handle = this.#options.start(grant, identity, ordinal)
      const result = await leg.handle.result
      if (result.type !== 'admitted') throw new Error('TURN negotiation ended before admission')
      await this.#admit(service, leg, result.lane, encodeBase64Url(grant.grantId))
    } finally {
      delete leg.handle
      delete leg.detachedDuringAdmission
      if (service.replacement === leg) {
        delete service.replacement
        closeSlot(leg)
      }
    }
  }

  #canPublish(service: Service, leg: Leg, lane: PeerAdmittedLane): boolean {
    return this.#services.get(service.id) === service && !sameLane(leg.detachedDuringAdmission, lane) && this.#available(lane)
  }

  async #rejectAdmission(lane: PeerAdmittedLane): Promise<never> {
    await this.#options.release(lane)
    throw new Error('TURN lane withdrawn before admission settled')
  }

  async #admit(service: Service, leg: Leg, lane: PeerAdmittedLane, grantId: string): Promise<void> {
    if (!this.#canPublish(service, leg, lane)) return this.#rejectAdmission(lane)
    const old = service.current
    const replacing = leg !== old
    const predecessor = replacing ? old.lane : undefined
    const retirement = predecessor && this.#options.session.retireLaneIfCovered(predecessor, lane)
    if (predecessor && !retirement) return this.#rejectAdmission(lane)

    const drain = predecessor && this.#releaseLane(service, old, predecessor, retirement)
    try {
      // Claiming retirement can synchronously notify route, content and trace observers.
      if (!this.#canPublish(service, leg, lane)) return await this.#rejectAdmission(lane)
      leg.lane = lane
      leg.grantId = grantId
      // Require authenticated block delivery before clearing retry debt, so a
      // blackhole or flapping TURN path cannot reset backoff on empty handshakes.
      if (service.failures > 0) leg.awaitingDelivery = true
      else delete leg.awaitingDelivery
      if (replacing) {
        service.current = leg
        delete service.replacement
      }
      this.settlingUntil = this.#options.now() + SETTLING_MS
      this.#options.trace?.('turn_path_admitted', { serviceId: service.id, grantId }, leg.identity, lane)
    } finally {
      if (replacing) {
        try { await drain } finally { closeSlot(old) }
      }
    }
  }

  detached(path: PeerPathIdentity, lane: PeerAdmittedLane): void {
    for (const service of this.#services.values()) {
      for (const leg of [service.current, service.replacement]) {
        if (!leg?.identity || !equalDiagnosticIdentities(leg.identity, path)) continue
        if (sameLane(leg.lane, lane)) {
          this.#closeLane(service, leg, lane, 'lane_lost')
          this.#releaseCoolingService(service)
          this.#retry(service)
        } else if (leg.handle) {
          leg.detachedDuringAdmission = lane
        }
      }
    }
  }

  #retry(retry: Service | FullRequest): void {
    if ('id' in retry ? this.#services.get(retry.id) !== retry : this.#plan[retry.mode] !== retry) return
    const service = 'id' in retry ? retry : undefined
    retry.due = this.#options.now() + (BACKOFF_MS[retry.failures++] ?? Infinity)
    if (service) {
      // A failure while the current lane stays live belongs to its refresh or replacement;
      // delivery on the outgoing lane must not forgive that backoff.
      if (service.current.lane) delete service.current.awaitingDelivery
      if (this.#exhausted(service)) {
        // Keep the exhausted service in the activation, so another full grant cannot restart its retry budget.
        closeSlot(service.current)
      }
    }
  }

  #closeLane(service: Service, leg: Leg, lane: PeerAdmittedLane, reason: 'owner_closed' | 'lane_lost'): void {
    delete leg.lane
    delete leg.awaitingDelivery
    if (this.#services.get(service.id) === service) this.settlingUntil = this.#options.now() + SETTLING_MS
    this.#options.trace?.('turn_path_closed', {
      serviceId: service.id, ...(leg.grantId && { grantId: leg.grantId }), reason,
    }, leg.identity, lane)
    delete leg.grantId
  }

  #releaseLane(service: Service, leg: Leg, lane: PeerAdmittedLane, retirement?: Promise<void>): Promise<void> {
    if (sameLane(leg.lane, lane)) this.#closeLane(service, leg, lane, 'owner_closed')
    return this.#options.release(lane, retirement)
  }

  async #release(service: Service, leg: Leg): Promise<void> {
    if (leg.handle) {
      leg.handle.cancel('last-activation')
      await leg.handle.result
    }
    const lane = leg.lane
    if (lane) await this.#releaseLane(service, leg, lane)
  }

  #abortRequests(): void {
    const pending = [...this.#requests.values()]
    this.#requests.clear()
    for (const request of pending) request.cancel.abort()
  }

  reset(): Promise<void> {
    if (this.#resetting) return this.#resetting
    const services = [...this.#services.values()]
    this.#services = new Map()
    this.#abortRequests()
    this.#unsubscribe?.()
    this.#unsubscribe = undefined
    this.#pressure.reset()
    this.#plan = new TURNRequestPlan()
    this.settlingUntil = 0
    if (!services.length) return Promise.resolve()
    this.#resetting = Promise.resolve().then(async () => {
      await Promise.allSettled(services.map(async service => {
        const legs = service.replacement ? [service.current, service.replacement] : [service.current]
        // An admitted result can still be handing its lane back after cancellation.
        // Its slot belongs to this attempt until both the handoff and lane cleanup finish.
        await Promise.allSettled([service.work, ...legs.map(leg => this.#release(service, leg))])
        for (const leg of legs) closeSlot(leg)
      }))
      this.#resetting = undefined
    })
    return this.#resetting
  }
}
