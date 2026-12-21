// The same two characters must be ignored on both sides of a SQLite substring search.
export const JOIN_CONTROLS = ['\u200C', '\u200D'] as const

export function stripJoinControls(value: string): string {
  return JOIN_CONTROLS.reduce((text, mark) => text.replaceAll(mark, ''), value)
}

// Whole-string NFKC would merge names like 阿明² and 阿明2, and turn a list
// marker like ① into a digit adjoining a phone number.
const WIDTH_FORMS = /[\uFF01-\uFFEE]+/gu

export function foldWidth(value: string): string {
  return value.replace(WIDTH_FORMS, forms => forms.normalize('NFKC'))
}
