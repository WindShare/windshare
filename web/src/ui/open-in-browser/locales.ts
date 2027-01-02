import type { InAppBrowser, InAppBrowserApp, InAppBrowserPlatform } from '../../document/in-app-browser'
import type { Language } from '../preferences/model'

export interface OpenInBrowserCopy {
  readonly title: string
  readonly reason: (app: InAppBrowserApp) => string
  readonly pickupReason: string
  readonly pickupLabel: string
  readonly pointerLabel: (platform: InAppBrowserPlatform) => string
  readonly stepOnePrefix: (platform: InAppBrowserPlatform) => string
  readonly stepOneSuffix: (platform: InAppBrowserPlatform) => string
  readonly stepTwoPrefix: string
  readonly openInBrowserMenu: (browser: InAppBrowser) => string
  readonly manualStepOne: string
  readonly manualStepTwo: string
  readonly copyLink: string
  readonly copied: string
  readonly copyRetry: string
  readonly copyFallback: string
  readonly linkInputLabel: string
  readonly stepsLabel: string
  readonly menuButtonLabel: string
}

const en: OpenInBrowserCopy = {
  title: 'Open in your browser',
  pickupReason: 'Open the pickup page in your browser, then enter the 9-digit code there.',
  pickupLabel: 'Pickup page',
  reason: app => `${app === 'wechat' ? 'WeChat' : 'QQ'}’s built-in browser can’t save files.`,
  pointerLabel: platform => platform === 'desktop' ? 'Open above' : 'Tap here',
  stepOnePrefix: platform => platform === 'desktop' ? 'Click' : 'Tap',
  stepOneSuffix: platform => platform === 'desktop' ? 'or the browser button above' : 'in the top right',
  stepTwoPrefix: 'Choose',
  openInBrowserMenu: browser => {
    if (browser.app === 'qq') return 'Open in Browser'
    if (browser.platform === 'ios') return 'Open in Default Browser'
    if (browser.platform === 'desktop') return 'Open with Default Browser'
    return 'Open in Browser'
  },
  manualStepOne: 'Copy the link below',
  manualStepTwo: 'Paste and open it in your system browser',
  copyLink: 'Copy link',
  copied: 'Link copied',
  copyRetry: 'Try again',
  copyFallback: 'Select and copy the link below',
  linkInputLabel: 'Share link',
  stepsLabel: 'How to open',
  menuButtonLabel: 'More menu',
}

const zh: OpenInBrowserCopy = {
  title: '在浏览器中打开',
  pickupReason: '请在系统浏览器打开取件页，再输入九位取件码。',
  pickupLabel: '取件页地址',
  reason: app => `${app === 'wechat' ? '微信' : 'QQ'}内置浏览器无法直接保存文件`,
  pointerLabel: platform => platform === 'desktop' ? '点右上角打开' : '点这里',
  stepOnePrefix: () => '点击右上角',
  stepOneSuffix: platform => platform === 'desktop' ? '或浏览器图标' : '',
  stepTwoPrefix: '选择',
  openInBrowserMenu: browser => {
    if (browser.app === 'qq') return '在浏览器打开'
    if (browser.platform === 'ios') return '在默认浏览器中打开'
    if (browser.platform === 'desktop') return '使用默认浏览器打开'
    return '在浏览器中打开'
  },
  manualStepOne: '复制下方链接',
  manualStepTwo: '在系统浏览器中粘贴打开',
  copyLink: '复制链接',
  copied: '已复制链接',
  copyRetry: '重试复制',
  copyFallback: '请全选复制下方链接',
  linkInputLabel: '分享链接',
  stepsLabel: '打开步骤',
  menuButtonLabel: '更多菜单',
}

export const openInBrowserCopy = { en, 'zh-CN': zh } satisfies Record<Language, OpenInBrowserCopy>
