import { createHash, randomBytes } from 'node:crypto'

const ALPHABET = '0123456789ABCDEFGHJKMNPQRSTVWXYZ'
const ENTROPY_BYTES = 10
const CODE_LENGTH = 16
const PREFIX = 'WS'

export function generateCode(entropy = randomBytes(ENTROPY_BYTES)): string {
  if (entropy.length !== ENTROPY_BYTES) throw new RangeError('invalid entropy length')
  let bits = 0
  let buffer = 0
  let code = ''
  for (const byte of entropy) {
    buffer = (buffer << 8) | byte
    bits += 8
    while (bits >= 5) {
      bits -= 5
      code += ALPHABET.charAt((buffer >>> bits) & 31)
    }
  }
  return code
}

export function canonicalCode(input: unknown): string | null {
  if (typeof input !== 'string') return null
  const compact = input.replace(/[\s-]/gu, '')
  if (!/^[a-z0-9]+$/i.test(compact)) return null
  let code = compact.toUpperCase().replaceAll('O', '0').replace(/[IL]/g, '1')
  if (code.length === CODE_LENGTH + PREFIX.length && code.startsWith(PREFIX)) code = code.slice(PREFIX.length)
  return code.length === CODE_LENGTH && [...code].every(char => ALPHABET.includes(char)) ? code : null
}

export function displayCode(code: string): string {
  return [PREFIX, code.slice(0, 4), code.slice(4, 8), code.slice(8, 12), code.slice(12)].join('-')
}

export function hashCode(code: string): string {
  return createHash('sha256').update('windshare/supershare-code/v1\0').update(code).digest('hex')
}

export function hashSource(source: string): string {
  return createHash('sha256').update('windshare/supershare-source/v1\0').update(source).digest('hex')
}
