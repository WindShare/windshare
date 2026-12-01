import { readFileSync } from 'node:fs'
import type { Plugin } from 'vite'
import { renderHostedInstallerScript } from './release-downloads.js'

const installerScriptPath = new URL('../../scripts/install/get-wind.sh', import.meta.url)

// Official frontend builds emit only the versionless hosted get-wind.sh script.
// /downloads/latest, /downloads/manifest.json, and release archives belong to
// the regional downloads layer so web deploys stay decoupled from binary syncs.
export function releaseInstallerAssets(
  officialDownloads: boolean,
  downloadBase?: string,
): Plugin {
  return {
    name: 'windshare-release-installer-assets',
    generateBundle() {
      if (!officialDownloads) return
      const source = readFileSync(installerScriptPath, 'utf8')
      const hostedScript = renderHostedInstallerScript(source, downloadBase)
      this.emitFile({ type: 'asset', fileName: 'get-wind.sh', source: hostedScript })
    },
  }
}
