/**
 * Prefer the standard async Clipboard API on HTTPS origins so modern WebViews
 * avoid deprecated DOM selection hacks. Keep `copyViaSelection` for non-HTTPS
 * origins (where it runs synchronously before any `await`) and Chromium
 * WebViews whose transient activation survives fast rejections; if WebKit drops
 * the gesture after an async rejection, the caller shows a manual input fallback.
 */
export async function copyShareUrl(url: string): Promise<boolean> {
  if (typeof navigator !== 'undefined' && typeof navigator.clipboard?.writeText === 'function') {
    try {
      await navigator.clipboard.writeText(url)
      return true
    } catch {
      // Fall through to legacy selection copy; callers expose a manual input if WebKit drops the gesture.
    }
  }
  return copyViaSelection(url)
}

function copyViaSelection(text: string): boolean {
  if (typeof document === 'undefined' || document.body === null) return false
  const field = document.createElement('textarea')
  field.value = text
  field.setAttribute('readonly', '')
  // Keep 16px font size so iOS WKWebView does not auto-zoom when focusing the fallback field.
  field.style.position = 'fixed'
  field.style.top = '0'
  field.style.left = '-9999px'
  field.style.fontSize = '16px'
  field.style.opacity = '0'
  document.body.appendChild(field)
  try {
    field.focus()
    field.select()
    field.setSelectionRange(0, text.length)
    return typeof document.execCommand === 'function' && document.execCommand('copy')
  } catch {
    return false
  } finally {
    field.remove()
  }
}
