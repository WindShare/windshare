const SLOT_DIGITS = 3
const SECRET_DIGITS = 6
const GROUP_DIGITS = 3

declare const slot: unique symbol
declare const secret: unique symbol
export type PairingSlot = string & { readonly [slot]: true }
export type PairingSecret = string & { readonly [secret]: true }

export function assertPairingSlot(raw: string): asserts raw is PairingSlot {
  if (typeof raw !== 'string' || raw.length !== SLOT_DIGITS || /\D/u.test(raw)) {
    throw new TypeError('Invalid pairing slot')
  }
}

export class PairingCode {
  // Private fields keep credentials out of object spreads, logs and JSON.
  readonly #digits: string

  constructor(raw: string) {
    const digits = raw.replaceAll(/[ -]/gu, '')
    if (digits.length !== SLOT_DIGITS + SECRET_DIGITS || /\D/u.test(digits)) {
      throw new TypeError('Invalid pairing code')
    }
    this.#digits = digits
  }

  slot(): PairingSlot {
    return this.#digits.slice(0, SLOT_DIGITS) as PairingSlot
  }

  secretDigits(): PairingSecret {
    return this.#digits.slice(SLOT_DIGITS) as PairingSecret
  }

  digits(): string {
    return this.#digits
  }

  display(): string {
    const secret = this.secretDigits()
    return `${this.slot()} ${secret.slice(0, GROUP_DIGITS)} ${secret.slice(GROUP_DIGITS)}`
  }
}
