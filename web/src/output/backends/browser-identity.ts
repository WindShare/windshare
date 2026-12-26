const MI_BROWSER_UA = /\bMi(?:ui)?Browser\//i
const MI_BROWSER_BRAND = 'XiaoMiBrowser'

export interface BrowserIdentity {
  readonly userAgent?: string
  readonly userAgentData?: { readonly brands?: readonly { readonly brand: string }[] }
}

// A Xiaomi device can also run stock Chrome, which opens the system picker normally.
export function isMiBrowser(browser?: BrowserIdentity): boolean {
  return MI_BROWSER_UA.test(browser?.userAgent ?? '') ||
    browser?.userAgentData?.brands?.some(({ brand }) => brand === MI_BROWSER_BRAND) === true
}
