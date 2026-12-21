import { message } from '../../ui/locale'
import { deviceErrors } from '../../ui/locales/device'

const limits = {
  en: {
    account: 'Account device slots are full. Try again after a slot is freed or ask the node owner to approve this code.',
    node: 'This relay is full. Ask the node owner to free a credential slot, then try again.',
  },
  'zh-CN': {
    account: '账号设备名额已满。可在腾出名额后重试，或由节点所有者批准此配对码。',
    node: '中转凭据已满，请联系节点所有者腾出名额后重试。',
  },
}

export const completionErrors = {
  ...deviceErrors,
  account_credential_capacity: message(limits, 'account'),
  credential_capacity: message(limits, 'node'),
}
