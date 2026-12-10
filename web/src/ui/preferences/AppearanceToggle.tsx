import { shellCopy } from '../locales/shell'
import { ReceiverIcon, type ReceiverIconName } from '../receiver-presentation/ReceiverIcon'
import type { Appearance } from './model'
import { usePreferences } from './use-preferences'

const APPEARANCE_ORDER: readonly Appearance[] = ['system', 'light', 'dark']
const APPEARANCE_META = {
  system: { icon: 'monitor', label: 'appearanceSystem' },
  light: { icon: 'sun', label: 'appearanceLight' },
  dark: { icon: 'moon', label: 'appearanceDark' },
} as const satisfies Record<Appearance, { icon: ReceiverIconName; label: keyof typeof shellCopy.en }>

export function AppearanceToggle({ className = 'appearance-toggle' }: { readonly className?: string }) {
  const { language, appearance, update } = usePreferences()
  const next = APPEARANCE_ORDER[(APPEARANCE_ORDER.indexOf(appearance) + 1) % APPEARANCE_ORDER.length] ?? 'system'
  const meta = APPEARANCE_META[appearance]
  const label = shellCopy[language][meta.label]
  return <button
    className={className}
    type="button"
    aria-label={label}
    title={label}
    onClick={() => update({ appearance: next })}
  >
    <ReceiverIcon name={meta.icon} />
  </button>
}
