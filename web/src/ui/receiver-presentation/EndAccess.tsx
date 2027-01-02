import { useRef, useState } from 'react'
import type { DocumentRuntimeViewProps } from '../../document/owner'
import type { ReceiverController } from '../controller'
import { DetailSheet } from '../controls/DetailSheet'
import { receiverCopy } from '../locales/receiver'
import { useCopy } from '../preferences/use-preferences'

type ExitPlan = NonNullable<ReturnType<ReceiverController['prepareEndAccess']>>

export function EndAccess({ controller, onEndAccess }: {
  readonly controller: ReceiverController
  readonly onEndAccess: DocumentRuntimeViewProps['onEndAccess']
}) {
  const t = useCopy(receiverCopy).connection
  const button = useRef<HTMLButtonElement>(null)
  const [plan, setPlan] = useState<ExitPlan | null>(null)
  const [selected, setSelected] = useState<ReadonlySet<string>>(() => new Set())
  const begin = () => {
    const next = controller.prepareEndAccess()
    if (!next) return
    if (!next.busy && !next.copies.length) return onEndAccess()
    setSelected(new Set())
    setPlan(next)
  }
  const close = () => setPlan(null)
  const toggle = (id: string) => setSelected(previous => {
    const next = new Set(previous)
    if (next.has(id)) next.delete(id)
    else next.add(id)
    return next
  })

  return <>
    <button ref={button} type="button" className="quiet-action" onClick={begin}>{t.endAccess}</button>
    {plan && <DetailSheet title={t.endAccess} onClose={close} returnFocus={button}>
      {plan.busy && <p>{t.interrupt}</p>}
      {plan.copies.length > 0 && <fieldset className="visit-copies">
        <legend>{t.removeCopies}</legend>
        <p>{t.copiesDetail}</p>
        {plan.copies.map(copy => <label key={copy.taskId}>
          <input type="checkbox" checked={selected.has(copy.taskId)} onChange={() => toggle(copy.taskId)} />
          <bdi>{copy.fileName}</bdi>
        </label>)}
      </fieldset>}
      <div className="task-actions">
        <button type="button" className="quiet-action" onClick={close}>{t.cancel}</button>
        <button type="button" className="primary-action"
          onClick={() => onEndAccess(selected.size ? plan.cleanup(selected) : undefined)}>{t.endAccess}</button>
      </div>
    </DetailSheet>}
  </>
}
