import type { failures as English } from '../en/failures'

export const failures: typeof English = {
  switchFailed: '无法打开新分享，已返回原分享。',
  attemptedShareId: '未能打开的分享 ID',
  invalidLink: '分享链接或密钥无效。请重新打开原链接，或让发送方重新分享。',
  secureContext: '此浏览器无法解密分享，请使用支持安全连接的浏览器打开原链接。',
  open: '无法打开分享。请重新打开原链接，并确认发送方在线。',
  shareEnded: '分享已结束，请向发送方获取新链接。',
  relayAccessDenied: '中转已拒绝此分享的访问。',
  permissionDenied: '未授予文件夹访问权限。请允许访问所选文件夹后重试。',
  action: '无法完成此下载操作。',
  directory: '无法加载此文件夹。',
  directorySourceChanged: '发送方已更改或移除此文件夹。请让发送方重新分享并打开新链接。',
  fileSourceChanged: '发送方已更改或移除此文件。请让发送方重新分享并打开新链接。',
  browserCatalogLimit: '此分享包含的项目过多，已超出当前浏览器标签页的目录缓存上限。可刷新页面重置缓存以查看其他文件夹、缩小下载范围，或安装 WindShare 并使用 wind get 和此分享链接下载。',
  shareCatalogLimit: '此分享已达到发送方的在线目录数量上限。请让发送方分批分享较小的文件夹，或打包后再分享。',
  preview: '无法预览此文件。',
  frame: '无法加载所选视频帧。',
  history: '无法加载此浏览器中保存的下载记录。',
  replacementNotFound: path => `此路径下已不再分享「${path}」。`,
  restoreTargetMissing: folder => `找不到目标文件夹「${folder}」，它可能已被移动、重命名或删除。`,
  technical: '技术详情',
}
