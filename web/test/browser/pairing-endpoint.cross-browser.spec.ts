import { expect, test } from '@playwright/test'
import { loadVectorFile } from '../vectors'
import { BROWSER_CONTRACT_HOST_PATH } from './contract-host'

test('browser URL parsing agrees with Go on the pairing identity and both dial targets', async ({ page }) => {
  const vectors = loadVectorFile(new URL('../../../core/testvectors/pairing.json', import.meta.url))
  const group = vectors.cases.find(item => item.name === 'endpoints')
  if (!Array.isArray(group?.accepted) || !Array.isArray(group.rejected)) throw new Error('Missing pairing endpoints')
  const accepted = group.accepted as { raw: string; baseURL: string; senderURL: string; joinURL: string }[]
  const rejected = group.rejected as string[]
  const inputs = [...accepted.map(entry => entry.raw), ...rejected]

  await page.goto(BROWSER_CONTRACT_HOST_PATH)
  const actual = await page.evaluate(async addresses => {
    const path = '/src/network/contracts/pairing-endpoint.ts'
    const { canonicalPairingEndpoint } = await import(path) as typeof import('../../src/network/contracts/pairing-endpoint')
    return addresses.map(raw => {
      try { return canonicalPairingEndpoint(raw) }
      catch (error) {
        if (!(error instanceof TypeError)) throw error
        return null
      }
    })
  }, inputs)

  accepted.forEach(({ raw, ...expected }, index) => expect(actual[index], raw).toEqual(expected))
  rejected.forEach((raw, index) => expect(actual[accepted.length + index], raw).toBeNull())
})
