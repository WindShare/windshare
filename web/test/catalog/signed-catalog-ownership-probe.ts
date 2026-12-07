import { CatalogClient, CatalogClientError } from '../../src/catalog/client'
import type { CatalogPageStore } from '../../src/catalog/page-store'
import type { CatalogPageRequest } from '../../src/catalog/records'
import { encodeBase64Url } from '../../src/crypto/bytes'
import { createSignedCatalogFixture, signedCatalogIdentity } from './signed-catalog-fixture'

export interface SignedCatalogOwnershipProbeResult {
  readonly crossPageNameRejected: boolean
  readonly crossPageNodeRejected: boolean
  readonly crossDirectoryNodeRejected: boolean
  readonly everyCollisionReportedAsProtocol: boolean
  readonly firstDirectoryCommitSurvived: boolean
}

export async function runSignedCatalogOwnershipProbe(
  store: CatalogPageStore,
): Promise<SignedCatalogOwnershipProbeResult> {
  const fixture = await createSignedCatalogFixture()
  const objects = new Map<string, Uint8Array<ArrayBuffer>>()
  const nameDirectory = signedCatalogIdentity(0x61)
  const nodeDirectory = signedCatalogIdentity(0x62)
  const firstOwnerDirectory = signedCatalogIdentity(0x63)
  const secondOwnerDirectory = signedCatalogIdentity(0x64)
  const firstNode = signedCatalogIdentity(0x51)
  const secondNode = signedCatalogIdentity(0x52)
  const replayedNode = signedCatalogIdentity(0x53)
  const crossDirectoryNode = signedCatalogIdentity(0x54)

  await addTwoPageCatalog(objects, fixture, {
    directoryId: nameDirectory,
    generation: signedCatalogIdentity(0x71),
    first: { id: firstNode, name: 'STRASSE' },
    second: { id: secondNode, name: 'Straße' },
  })
  await addTwoPageCatalog(objects, fixture, {
    directoryId: nodeDirectory,
    generation: signedCatalogIdentity(0x72),
    first: { id: replayedNode, name: 'alpha' },
    second: { id: replayedNode, name: 'beta' },
  })
  await addSinglePageCatalog(
    objects,
    fixture,
    firstOwnerDirectory,
    signedCatalogIdentity(0x73),
    crossDirectoryNode,
    'first-owner',
  )
  await addSinglePageCatalog(
    objects,
    fixture,
    secondOwnerDirectory,
    signedCatalogIdentity(0x74),
    crossDirectoryNode,
    'second-owner',
  )

  const protocolFailures: unknown[] = []
  const clients: CatalogClient[] = []
  const createClient = (): CatalogClient => {
    const created = new CatalogClient({
      descriptor: fixture.descriptor,
      operations: {
        fetchPage: async (request) => {
          const object = objects.get(requestKey(request))
          if (object === undefined) throw new Error('Signed collision fixture received an unknown page request')
          return object
        },
        failProtocol: async (reason) => { protocolFailures.push(reason) },
      },
      store,
    })
    clients.push(created)
    return created
  }
  try {
    // Each protocol violation terminates its own CatalogClient instance; reuse the
    // injected store across fresh instances to verify committed-ownership survival.
    const crossPageNameRejected = await rejectsProtocol(createClient().loadDirectory(nameDirectory))
    const crossPageNodeRejected = await rejectsProtocol(createClient().loadDirectory(nodeDirectory))
    const crossDirectoryClient = createClient()
    await crossDirectoryClient.loadDirectory(firstOwnerDirectory)
    const crossDirectoryNodeRejected = await rejectsProtocol(
      crossDirectoryClient.loadDirectory(secondOwnerDirectory),
    )
    return Object.freeze({
      crossPageNameRejected,
      crossPageNodeRejected,
      crossDirectoryNodeRejected,
      everyCollisionReportedAsProtocol: protocolFailures.length === 3,
      firstDirectoryCommitSurvived: store.loadDirectory(
        encodeBase64Url(firstOwnerDirectory),
      ) !== undefined,
    })
  } finally {
    for (const client of clients) client.close()
    fixture.close()
  }
}

async function addTwoPageCatalog(
  objects: Map<string, Uint8Array<ArrayBuffer>>,
  fixture: Awaited<ReturnType<typeof createSignedCatalogFixture>>,
  input: {
    readonly directoryId: Uint8Array<ArrayBuffer>
    readonly generation: Uint8Array<ArrayBuffer>
    readonly first: { readonly id: Uint8Array<ArrayBuffer>; readonly name: string }
    readonly second: { readonly id: Uint8Array<ArrayBuffer>; readonly name: string }
  },
): Promise<void> {
  const first = await fixture.sealPage({
    directoryId: input.directoryId,
    generation: input.generation,
    pageIndex: 0,
    pageCount: 2,
    previousCommitment: new Uint8Array(32),
    entries: [{ kind: 'file', ...input.first }],
  })
  const second = await fixture.sealPage({
    directoryId: input.directoryId,
    generation: input.generation,
    pageIndex: 1,
    pageCount: 2,
    previousCommitment: first.commitment,
    entries: [{ kind: 'file', ...input.second }],
  })
  objects.set(requestKey({ directoryId: input.directoryId, pageIndex: 0 }), first.object)
  objects.set(requestKey({ directoryId: input.directoryId, pageIndex: 1 }), second.object)
}

async function addSinglePageCatalog(
  objects: Map<string, Uint8Array<ArrayBuffer>>,
  fixture: Awaited<ReturnType<typeof createSignedCatalogFixture>>,
  directoryId: Uint8Array<ArrayBuffer>,
  generation: Uint8Array<ArrayBuffer>,
  nodeId: Uint8Array<ArrayBuffer>,
  name: string,
): Promise<void> {
  const sealed = await fixture.sealPage({
    directoryId,
    generation,
    pageIndex: 0,
    pageCount: 1,
    previousCommitment: new Uint8Array(32),
    entries: [{ kind: 'file', id: nodeId, name }],
  })
  objects.set(requestKey({ directoryId, pageIndex: 0 }), sealed.object)
}

function requestKey(request: Pick<CatalogPageRequest, 'directoryId' | 'pageIndex'>): string {
  return `${encodeBase64Url(request.directoryId)}:${request.pageIndex}`
}

async function rejectsProtocol(operation: Promise<unknown>): Promise<boolean> {
  try {
    await operation
    return false
  } catch (error) {
    return error instanceof CatalogClientError &&
      error.message === 'Authenticated catalog traffic violated its protocol'
  }
}
