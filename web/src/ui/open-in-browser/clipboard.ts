/**
 * Copy text using the async Clipboard API when available, falling back to a
 * temporary read-only textarea for restricted in-app WebViews.
 */
export async function copyShareUrl(url: string): Promise<boolean> {
  if (typeof navigator !== 'undefined' && typeof navigator.clipboard?.writeText === 'function') {
    try {
      await navigator.clipboard.writeText(url)
      return true
    } catch {
      // Restricted WebViews often reject navigator.clipboard outside narrow gestures.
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
