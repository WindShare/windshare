import type { keyInput as English } from '../en/key-input'

export const keyInput: typeof English = {
  inputLabel: '分享链接或密钥',
  inputPlaceholder: '粘贴分享链接或密钥',
  pasteLabel: '从剪贴板粘贴',
  paste: '粘贴',
  reading: '读取中',
  clipboardReading: '正在读取剪贴板…',
  clipboardPasted: actionLabel => `已粘贴，点击「${actionLabel}」即可继续。`,
  clipboardEmpty: '剪贴板为空，请复制分享链接后重试。',
  clipboardUnavailable: '无法读取剪贴板，请直接在输入框中粘贴。',
  invalidInput: '请输入有效的分享链接或密钥。',
  openingShare: '正在准备分享链接…',
  openShareFailed: '无法生成分享链接，请重试，或粘贴完整分享链接。',
  openShareRequiresFullLink: '当前页面无法仅凭密钥生成链接，请粘贴完整分享链接。',
}
