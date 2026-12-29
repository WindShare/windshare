import { expect, test } from '@playwright/test'
import { loadVectorFile } from '../vectors'
import { BROWSER_CONTRACT_HOST_PATH } from './contract-host'

test('browser URL parsing preserves the shared relay address contract', async ({ page }) => {
  const vectors = loadVectorFile(new URL('../../../core/testvectors/v2-session.json', import.meta.url))
  const group = vectors.cases.find(item => item.name === 'v2-relay-endpoint-normalization')
  if (!Array.isArray(group?.cases) || group.cases.length === 0) throw new Error('Missing relay endpoint vectors')
  const cases = group.cases as { name: string; relayBaseUrl: string; accepted: boolean; dialEndpoint?: string }[]

  await page.goto(BROWSER_CONTRACT_HOST_PATH)
  const actual = await page.evaluate(async inputs => {
    const path = '/src/network/contracts/relay-endpoint.ts'
    const { canonicalRelayDialEndpoint } = await import(path) as typeof import('../../src/network/contracts/relay-endpoint')
    return inputs.map(raw => {
      try { return canonicalRelayDialEndpoint(raw) }
      catch (error) {
        if (!(error instanceof TypeError)) throw error
        return null
      }
    })
  }, cases.map(item => item.relayBaseUrl))

  cases.forEach((item, index) => {
    expect(actual[index], item.name).toBe(item.accepted ? item.dialEndpoint : null)
  })
})
