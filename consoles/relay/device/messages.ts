import { message } from '../../ui/locale'
import { deviceErrors } from '../../ui/locales/device'

const limits = {
  en: {
    account: 'This relay has no free account device slots. Ask the node owner to free one, then try again, or choose another relay.',
    node: 'This relay is full. Ask the node owner to free a credential slot, then try again.',
  },
  'zh-CN': {
    account: '此中转的账号设备名额已满。请联系节点所有者腾出名额后重试，或使用其他中转。',
    node: '中转凭据已满，请联系节点所有者腾出名额后重试。',
  },
}

export const completionErrors = {
  ...deviceErrors,
  account_credential_capacity: message(limits, 'account'),
  credential_capacity: message(limits, 'node'),
}
