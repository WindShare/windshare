import { FocusPage } from '../../ui/FocusPage'
import { Frame, ReadError, SessionWait } from '../../ui/layout'
import { message } from '../../ui/locale'
import { relayCopy } from '../locales'
import { useResource } from '../../ui/activity'
import { useCopy } from '../../ui/use-locale'
import { request } from '../../ui/request'
import { deviceCopy, deviceErrors } from '../../ui/locales/device'
import { takeFragment } from '../../ui/location'

const approval = takeFragment('approval') ?? ''
const messages = {
  ...deviceErrors,
  account_credential_capacity: message(relayCopy, 'accountDeviceLimit'),
  credential_capacity: message(relayCopy, 'nodeDeviceLimit'),
}
const redeem = (signal: AbortSignal) => request<{ ok: true }>('/api/enrollments/account', {
  signal, credentials: 'omit', data: { approval }, messages,
})
export function CompletionPage() {
  const t = useCopy(deviceCopy)
  const receipt = useResource(redeem)
  if (receipt.error) return <Frame area={t.title}>
    <FocusPage icon="alert" title={t.title}><ReadError error={receipt.error} retry={receipt.reload} /></FocusPage>
  </Frame>
  return <Frame area={t.title}>{receipt.value
    ? <FocusPage icon="check" title={t.done}><p className="lead" role="status">{t.finish}</p></FocusPage>
    : <SessionWait error={receipt.error} retry={receipt.reload} />}</Frame>
}
