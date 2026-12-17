import { writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'

import { expect, test } from '@playwright/test'
import { build, preview } from 'vite'

const WEB_ROOT = fileURLToPath(new URL('../../', import.meta.url))
const SUPPORT_ENTRY = join(WEB_ROOT, 'src/output/native-object/support.ts')
const CLIENT_ENTRY = join(WEB_ROOT, 'src/output/native-object/client.ts')
const SUPPORT_BUNDLE = 'native-support.js'
const CLIENT_BUNDLE = 'native-client.js'
const PAGE_NAME = 'native-support.html'
const CONTENT_SECURITY_POLICY = "default-src 'self'; img-src 'self' data:; worker-src 'self' blob:"

test('production native capability probe is read-only and path-opened OPFS worker runs under a same-origin Worker policy', async ({ page }, testInfo) => {
  const outDir = testInfo.outputPath('native-support-build')
  // Development serving transpiles raw .ts URLs, hiding Worker entry detection failures.
  // Build only these boundaries so ordinary contracts cover deployment without another full app build.
  await build({
    root: WEB_ROOT,
    logLevel: 'error',
    build: {
      outDir,
      copyPublicDir: false,
      lib: {
        entry: {
          'native-support': SUPPORT_ENTRY,
          'native-client': CLIENT_ENTRY,
        },
        formats: ['es'],
        fileName: (_format, entryName) => `${entryName}.js`,
      },
    },
  })
  await writeFile(join(outDir, PAGE_NAME), '<!doctype html><html><head><title>Native support</title><link rel="icon" href="data:,"></head><body></body></html>')
  const server = await preview({
    root: WEB_ROOT,
    logLevel: 'error',
    build: { outDir },
    preview: {
      host: '127.0.0.1', port: 0, strictPort: true,
      headers: { 'Content-Security-Policy': CONTENT_SECURITY_POLICY },
    },
  })
  try {
    const address = server.httpServer.address()
    if (address === null || typeof address === 'string') throw new Error('Production probe server has no TCP address')
    const origin = `http://127.0.0.1:${address.port}`
    const workers: string[] = []
    const errors: string[] = []
    page.on('worker', worker => workers.push(worker.url()))
    page.on('pageerror', error => errors.push(error.message))
    page.on('console', message => {
      if (message.type() === 'error') errors.push(message.text())
    })
    const response = await page.goto(`${origin}/${PAGE_NAME}`)
    expect(response?.headers()['content-security-policy']).toBe(CONTENT_SECURITY_POLICY)
    const result = await page.evaluate(async ({ supportPath, clientPath }) => {
      const probe = await import(supportPath) as typeof import('../../src/output/native-object/support')
      const client = await import(clientPath) as typeof import('../../src/output/native-object/client')
      const probeResult = await probe.probeNativeObjectSupport(window)

      // Read-only capability probing must not create any directory or temporary file in OPFS.
      const root = await navigator.storage.getDirectory()
      const rootEntriesAfterProbe: string[] = []
      const entries = (root as FileSystemDirectoryHandle & {
        keys?: () => AsyncIterable<string>
      }).keys?.()
      if (entries !== undefined) {
        for await (const name of entries) {
          rootEntriesAfterProbe.push(name)
        }
      }

      const objectName = `prod-smoke-${crypto.randomUUID()}.part`
      const io = await client.openNativeObject({ directoryName: 'windshare-tasks', objectName })
      try {
        await io.writeAt(0n, new TextEncoder().encode('windshare-opfs'))
        await io.flush()
      } finally {
        await io.close()
      }
      const tasksDir = await root.getDirectoryHandle('windshare-tasks')
      const handle = await tasksDir.getFileHandle(objectName)
      const persisted = await (await handle.getFile()).text()
      await tasksDir.removeEntry(objectName)
      return { probeResult, rootEntriesAfterProbe, persisted }
    }, { supportPath: `/${SUPPORT_BUNDLE}`, clientPath: `/${CLIENT_BUNDLE}` })
    // Chromium is required here: a failed capability probe must fail, never skip this regression.
    expect(result).toEqual({
      probeResult: { kind: 'supported' },
      rootEntriesAfterProbe: [],
      persisted: 'windshare-opfs',
    })
    expect(workers).toHaveLength(2)
    for (const workerUrl of workers) {
      expect(new URL(workerUrl).origin).toBe(origin)
      expect(new URL(workerUrl).pathname).toMatch(/\.js$/u)
    }
    expect(errors).toEqual([])
  } finally {
    await page.close()
    await server.close()
  }
})
