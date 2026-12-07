import type { Page } from '@playwright/test'

export interface PortableRelayCapabilitiesOptions {
  /**
   * Keeps OPFS `getDirectory` intact when `window.sessionStorage.getItem(key)`
   * equals `'enabled'`, allowing a later reload phase to exercise retained OPFS output.
   */
  readonly retainOpfsSessionStorageKey?: string
}

/**
 * Forces the browser onto the portable relay download path (no WebRTC peer
 * negotiation, no File System Access pickers, and no OPFS directory access).
 */
export async function installPortableRelayCapabilities(
  page: Page,
  options: PortableRelayCapabilitiesOptions = {},
): Promise<void> {
  await page.addInitScript((retainOpfsKey) => {
    Object.defineProperties(window, {
      RTCPeerConnection: { configurable: true, value: undefined },
      showDirectoryPicker: { configurable: true, value: undefined },
      showSaveFilePicker: { configurable: true, value: undefined },
    })
    const storage = navigator.storage
    const targets = new Set<object>()
    if (typeof StorageManager !== 'undefined') {
      targets.add(StorageManager.prototype)
    }
    if (storage !== undefined) {
      const prototype: unknown = Object.getPrototypeOf(storage)
      if (typeof prototype === 'object' && prototype !== null && prototype !== Object.prototype) {
        targets.add(prototype)
      }
      targets.add(storage)
    }
    if (targets.size === 0) return
    if (retainOpfsKey !== undefined) {
      try {
        if (window.sessionStorage.getItem(retainOpfsKey) === 'enabled') return
      } catch {
        // Opaque origins such as about:blank deny sessionStorage; continue disabling OPFS.
      }
    }
    // WebKit 27.2+ JSC garbage collection can reclaim an unreferenced navigator.storage
    // wrapper and materialize a fresh instance inheriting from StorageManager.prototype,
    // reverting an instance-only property override back to a function.
    for (const target of targets) {
      Object.defineProperty(target, 'getDirectory', {
        configurable: true,
        value: undefined,
      })
    }
  }, options.retainOpfsSessionStorageKey)
}
