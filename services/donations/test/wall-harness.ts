import { DatabaseSync, type SQLInputValue } from 'node:sqlite'
import type { DonationWallRpc, SuperShareCodesRpc } from '../src/env'
import type {
  AdminConfigPatch,
  AdminDonationsCursor,
  AdminDonationsFilter,
  AdminVisibilityCommand,
  CommitDonationInput,
  CreateAdminSessionInput,
  CreateCryptoIntentInput,
  CreateManualDonationInput,
  DonationProvider,
} from '../src/model'
import type { SqlStoragePort, Transaction } from '../src/sqlite'
import { SuperShareStore } from '../src/supershare/store'
import {
  WallStore,
  matchesIfNoneMatch,
  type WallStoreOptions,
} from '../src/wall-store'

export type AsyncWallStub = {
  [K in Exclude<keyof DonationWallRpc, keyof Rpc.DurableObjectBranded>]: DonationWallRpc[K] extends (...args: infer P) => infer R
    ? (...args: P) => Promise<R>
    : never
}

export type AsyncSuperShareStub = {
  [K in Exclude<keyof SuperShareCodesRpc, keyof Rpc.DurableObjectBranded>]: SuperShareCodesRpc[K] extends (...args: infer P) => infer R
    ? (...args: P) => Promise<R>
    : never
}

export interface SqlHarnessOptions {
  readonly onSqlExec?: (query: string, bindings: readonly unknown[]) => void
}

export interface WallHarnessOptions extends SqlHarnessOptions {
  readonly storeOptions?: WallStoreOptions
}

function createSqliteBinding(
  db: DatabaseSync,
  options?: SqlHarnessOptions,
): { readonly sqlPort: SqlStoragePort; readonly runTx: Transaction } {
  const sqlPort: SqlStoragePort = {
    exec(query: string, ...bindings: unknown[]): Iterable<Record<string, unknown>> {
      options?.onSqlExec?.(query, bindings)
      const stmt = db.prepare(query)
      const params = bindings as SQLInputValue[]
      const trimmed = query.trimStart().toUpperCase()
      if (trimmed.startsWith('SELECT')) {
        return stmt.iterate(...params) as Iterable<Record<string, unknown>>
      }
      stmt.run(...params)
      return []
    },
  }
  let inTx = false
  const runTx: Transaction = <T,>(closure: () => T): T => {
    // Enforce flat transaction boundaries so tests catch any accidental nested runTx calls.
    if (inTx) {
      throw new Error('nested SQLite transaction detected')
    }
    inTx = true
    db.exec('BEGIN')
    try {
      const result = closure()
      db.exec('COMMIT')
      return result
    } catch (error) {
      db.exec('ROLLBACK')
      throw error
    } finally {
      inTx = false
    }
  }
  return { sqlPort, runTx }
}

export function createWallStoreFromDb(
  db: DatabaseSync,
  options?: WallHarnessOptions,
): WallStore {
  const { sqlPort, runTx } = createSqliteBinding(db, options)
  return new WallStore(sqlPort, runTx, options?.storeOptions)
}

export function createInMemoryWallStoreWithDb(
  options?: WallHarnessOptions,
): { readonly store: WallStore; readonly db: DatabaseSync } {
  const db = new DatabaseSync(':memory:')
  return { store: createWallStoreFromDb(db, options), db }
}

export function createInMemoryWallStore(): WallStore {
  return createInMemoryWallStoreWithDb().store
}

export function createSuperShareStoreFromDb(
  db: DatabaseSync,
  options?: SqlHarnessOptions,
): SuperShareStore {
  const { sqlPort, runTx } = createSqliteBinding(db, options)
  return new SuperShareStore(sqlPort, runTx)
}

export function createInMemorySuperShareStoreWithDb(
  options?: SqlHarnessOptions,
): { readonly store: SuperShareStore; readonly db: DatabaseSync } {
  const db = new DatabaseSync(':memory:')
  return { store: createSuperShareStoreFromDb(db, options), db }
}

export function createWallNamespaceFromStore(
  store: WallStore,
  options?: {
    readonly onCall?: () => void
    readonly overrides?: Partial<AsyncWallStub>
  },
): DurableObjectNamespace<DonationWallRpc> {
  const track = (): void => {
    options?.onCall?.()
  }
  const baseStub: AsyncWallStub = {
    getPublicWall: async (ifNoneMatch: string | null) => {
      track()
      const snapshot = store.getPublicWallSnapshot()
      if (matchesIfNoneMatch(ifNoneMatch, snapshot.etag)) {
        return { notModified: true, etag: snapshot.etag }
      }
      return { notModified: false, etag: snapshot.etag, json: snapshot.json }
    },
    createCryptoIntent: async (input: CreateCryptoIntentInput) => {
      track()
      return store.createCryptoIntent(input)
    },
    getCryptoIntent: async (intentId: string, nowSec: number) => {
      track()
      return store.getCryptoIntent(intentId, nowSec)
    },
    hasDonation: async (provider: DonationProvider, externalId: string) => {
      track()
      return store.hasDonation(provider, externalId)
    },
    findExistingExternalIds: async (provider: DonationProvider, externalIds: readonly string[]) => {
      track()
      return store.findExistingExternalIds(provider, externalIds)
    },
    commitDonation: async (input: CommitDonationInput, nowSec: number) => {
      track()
      return store.commitDonation(input, nowSec)
    },
    commitDonationsBatch: async (inputs: readonly CommitDonationInput[], nowSec: number) => {
      track()
      return store.commitDonationsBatch(inputs, nowSec)
    },
    createManualDonation: async (input: CreateManualDonationInput, nowSec: number) => {
      track()
      return store.createManualDonation(input, nowSec)
    },
    consumeAdminLoginRateLimit: async (clientIp: string, nowSec: number) => {
      track()
      return store.consumeRateLimit('admin_login', clientIp, nowSec)
    },
    createAdminSession: async (input: CreateAdminSessionInput) => {
      track()
      return store.createAdminSession(input)
    },
    verifyAdminSession: async (sessionHash: string, nowSec: number) => {
      track()
      return store.verifyAdminSession(sessionHash, nowSec)
    },
    revokeAdminSession: async (sessionHash: string) => {
      track()
      store.revokeAdminSession(sessionHash)
    },
    getAdminConfig: async () => {
      track()
      return store.getConfig()
    },
    patchAdminConfig: async (patch: AdminConfigPatch) => {
      track()
      return store.patchConfig(patch)
    },
    listAdminDonations: async (
      afterCursor: AdminDonationsCursor | null,
      rawLimit: number | null,
      filter?: AdminDonationsFilter,
    ) => {
      track()
      return store.listAdminDonations(afterCursor, rawLimit, filter)
    },
    moderateDonationVisibility: async (donationId: string, command: AdminVisibilityCommand, nowSec: number) => {
      track()
      return store.moderateDonationVisibility(donationId, command, nowSec)
    },
  }
  const stub: AsyncWallStub = { ...baseStub, ...options?.overrides }
  return {
    idFromName: (name: string) => ({ toString: () => name }),
    get: () => stub,
  } as unknown as DurableObjectNamespace<DonationWallRpc>
}

export function createSuperShareNamespaceFromStore(
  store: SuperShareStore,
  options?: {
    readonly onCall?: () => void
    readonly overrides?: Partial<AsyncSuperShareStub>
  },
): DurableObjectNamespace<SuperShareCodesRpc> {
  const track = (): void => {
    options?.onCall?.()
  }
  const baseStub: AsyncSuperShareStub = {
    createCodes: async (...args) => {
      track()
      return store.createCodes(...args)
    },
    listCodeBatches: async (...args) => {
      track()
      return store.listCodeBatches(...args)
    },
    listBatchCodes: async (...args) => {
      track()
      return store.listBatchCodes(...args)
    },
    revokeCodes: async (...args) => {
      track()
      return store.revokeCodes(...args)
    },
    redeemCode: async (...args) => {
      track()
      return store.redeemCode(...args)
    },
  }
  const stub: AsyncSuperShareStub = { ...baseStub, ...options?.overrides }
  return {
    idFromName: (name: string) => ({ toString: () => name }),
    get: () => stub,
  } as unknown as DurableObjectNamespace<SuperShareCodesRpc>
}

export function createUnreachableSuperShareNamespace(): DurableObjectNamespace<SuperShareCodesRpc> {
  return {
    idFromName: (name: string) => ({ toString: () => name }),
    get: () => {
      throw new Error('unexpected SUPERSHARE_CODES Durable Object call in donation-only test')
    },
  } as unknown as DurableObjectNamespace<SuperShareCodesRpc>
}
