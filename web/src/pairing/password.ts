import sodium from 'libsodium-wrappers-sumo'
import { HASH_BYTES } from './spake2/suite'

// Part of the v1 pairing profile. The service cannot tune the cost per attempt.
const SCRYPT_N = 2 ** 15
const SCRYPT_R = 8
const SCRYPT_P = 1

// Imported only by the dedicated worker. Use libsodium for both the memory-hard
// step and the subgroup reduction so secret scalars never pass through JS BigInt.
export async function deriveScalar(password: Uint8Array, salt: Uint8Array): Promise<Uint8Array> {
  await sodium.ready
  const seed = sodium.crypto_pwhash_scryptsalsa208sha256_ll(
    password, salt, SCRYPT_N, SCRYPT_R, SCRYPT_P, HASH_BYTES,
  )
  let wide: Uint8Array | undefined
  try {
    // Widen the SHA-256-sized MHF output before little-endian reduction (§3.2).
    wide = sodium.crypto_hash_sha512(seed)
    const scalar = sodium.crypto_core_ed25519_scalar_reduce(wide)
    if (sodium.is_zero(scalar)) throw new Error('Invalid pairing scalar')
    return scalar
  } finally {
    seed.fill(0)
    wide?.fill(0)
  }
}
