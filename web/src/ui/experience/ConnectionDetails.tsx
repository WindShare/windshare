import { receiverCopy } from '../locales/receiver'
import { useCopy } from '../preferences/use-preferences'
import type { ReceiverPathActivitySnapshot } from '../../receiver/path-activity'
import { presentReceiverPathActivity } from '../connection/path-presentation'
import { PublicShareId } from '../connection/PublicShareId'
import { DownloadChannels } from '../connection/DownloadChannels'
import { DiagnosticsEntry } from '../diagnostics/DiagnosticsEntry'
import { AppIcon } from '../controls/AppIcon'
import { PORTAL_LINKS, SUPPORT_EMAIL } from '../portal/navigation'

export function ConnectionDetails({ status, path, publicShareId }: {
  readonly publicShareId: string | null
  readonly status: string
  readonly path: ReceiverPathActivitySnapshot
}) {
  const t = useCopy(receiverCopy).connection
  return <div className="connection-details">
    <p className="connection-privacy-note">
      <AppIcon name="lock" />
      <span>{t.privacy}</span>
    </p>
    <dl className="detail-inspector">
      <div className="detail-fact-row"><dt>{t.shareConnection}</dt><dd>{status}</dd></div>
      <div className="detail-fact-row"><dt>{t.contentPath}</dt><dd>{presentReceiverPathActivity(path, t) ?? t.noRecentData}</dd></div>
      {publicShareId && <div className="detail-fact-row">
        <dt>{t.publicShareId}</dt>
        <dd><PublicShareId key={publicShareId} id={publicShareId} /></dd>
      </div>}
    </dl>
    <DownloadChannels path={path} />
    <div className="connection-actions">
      <DiagnosticsEntry />
      <a className="diagnostics-support-link" href={PORTAL_LINKS.supportEmail}>
        {t.contactSupport} &middot; {SUPPORT_EMAIL}
      </a>
    </div>
  </div>
}
