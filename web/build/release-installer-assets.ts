import { readFileSync } from 'node:fs'
import type { Plugin } from 'vite'
import {
  renderHostedInstallerScript,
  type ReleaseDownloadsManifest,
} from './release-downloads.js'

const installerScriptPath = new URL('../../scripts/install/get-wind.sh', import.meta.url)

// Official frontend builds emit a hosted get-wind.sh (pointing to the split-line
// official downloads mirror for this exact release) and /downloads/latest so
// mainland and global users can install without touching GitHub directly.
export function releaseInstallerAssets(manifest: ReleaseDownloadsManifest | undefined): Plugin {
  return {
    name: 'windshare-release-installer-assets',
    generateBundle() {
      if (manifest === undefined) return
      const source = readFileSync(installerScriptPath, 'utf8')
      const hostedScript = renderHostedInstallerScript(source, manifest.version)
      this.emitFile({ type: 'asset', fileName: 'get-wind.sh', source: hostedScript })
      this.emitFile({ type: 'asset', fileName: 'downloads/latest', source: `${manifest.version}\n` })
    },
  }
}
