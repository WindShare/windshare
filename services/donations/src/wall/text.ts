// The same two characters must be ignored on both sides of a SQLite substring search.
export const JOIN_CONTROLS = ['\u200C', '\u200D'] as const

export function stripJoinControls(value: string): string {
  return JOIN_CONTROLS.reduce((text, mark) => text.replaceAll(mark, ''), value)
}

// Remove these before composition so an intervening mark cannot keep adjacent letters apart.
export function stripDefaultIgnorables(value: string): string {
  return value.replace(/\p{Default_Ignorable_Code_Point}/gu, '')
}
