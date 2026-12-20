import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { ESLint } from 'eslint'
import { describe, expect, it } from 'vitest'

const SERVICE_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')

async function blockedSpecifiers(
  eslint: ESLint,
  relFile: string,
  specifiers: readonly string[],
): Promise<string[]> {
  const source = specifiers
    .map((specifier, index) => `import type { T${index} } from '${specifier}'\nexport type U${index} = T${index}`)
    .join('\n')
  const results = await eslint.lintText(source, { filePath: path.join(SERVICE_ROOT, relFile) })
  const blockedLines = new Set(
    results
      .flatMap(result => result.messages)
      .filter(message => message.ruleId === 'no-restricted-imports')
      .map(message => message.line),
  )
  return specifiers.filter((_, index) => blockedLines.has(index * 2 + 1))
}

describe('ESLint wall policy import boundary', () => {
  it('keeps both root and nested domain modules independent of the worker runtime', async () => {
    const eslint = new ESLint({ cwd: SERVICE_ROOT })
    for (const [file, prefix] of [['src/sanitize.ts', './'], ['src/wall/visibility.ts', '../']] as const) {
      const blocked = [
        'cloudflare:workers',
        ...['worker', 'router', 'wall-do', 'admin/routes', 'checkout/route', 'webhooks/handlers', 'providers', 'supershare/codes-do']
          .map(name => prefix + name),
      ]
      expect(await blockedSpecifiers(eslint, file, [...blocked, prefix + 'model'])).toEqual(blocked)
    }
  })
})

describe('ESLint admin-ui import boundary', () => {
  it('allows only src/model imports and blocks server modules at every nesting depth', async () => {
    const eslint = new ESLint({ cwd: SERVICE_ROOT })

    expect(
      await blockedSpecifiers(eslint, 'admin-ui/src/api.ts', [
        '../../src/model',
        './codes/api',
      ]),
    ).toEqual([])
    expect(
      await blockedSpecifiers(eslint, 'admin-ui/src/codes/api.ts', [
        '../../../src/model',
        '../../../src/model.ts',
        '../api',
      ]),
    ).toEqual([])

    const topLevelDisallowed = [
      '../../src/env',
      '../../src/model-extra',
      '../../src/model/sub',
      '../../src',
    ] as const
    expect(await blockedSpecifiers(eslint, 'admin-ui/src/api.ts', topLevelDisallowed)).toEqual(
      topLevelDisallowed,
    )

    const nestedDisallowed = [
      '../../../src/env',
      '../../../src/supershare/store',
      '../../../src/supershare/model',
      './../../../src/http',
      'cloudflare:workers',
      'node:crypto',
    ] as const
    expect(await blockedSpecifiers(eslint, 'admin-ui/src/codes/api.ts', nestedDisallowed)).toEqual(
      nestedDisallowed,
    )
  })
})
