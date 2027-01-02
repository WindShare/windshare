import { describe, expect, it } from 'vitest'
import { declaredService, pickupRoute, type PickupNetwork } from '../../src/network/contracts/pickup-route'
import { loadVectorFile, type VectorCase } from '../vectors'

interface Routes extends VectorCase {
  readonly network: PickupNetwork
  readonly examples: readonly {
    readonly frontend: string
    readonly page: string
    readonly discovery: string
    readonly document: string
    readonly service: string
  }[]
  readonly rejected: readonly string[]
}

const vectors = loadVectorFile(new URL('../../../core/testvectors/pairing.json', import.meta.url))
const routes = vectors.cases.find(group => group.name === 'pickup-routes') as Routes

describe('frontend-bound pickup service', () => {
  it.each(routes.examples)('agrees with the sender on $frontend and $page', example => {
    for (const url of [example.frontend, example.page, example.page + '/?source=bookmark#portal']) {
      const route = pickupRoute(url, routes.network)
      if (route.kind === 'pinned') {
        expect(example.discovery).toBe('')
        expect(route.service).toBe(example.service)
        continue
      }
      expect(route.url).toBe(example.discovery)
      const resolve = () => declaredService(route, JSON.parse(example.document))
      if (example.service) expect(resolve()).toBe(example.service)
      else expect(resolve).toThrow(TypeError)
    }
  })

  it.each(routes.rejected)('rejects %j', raw => {
    expect(() => pickupRoute(raw, routes.network)).toThrow(TypeError)
  })
})
