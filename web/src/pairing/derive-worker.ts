import { deriveScalar } from './password'

interface Request {
  readonly password: Uint8Array<ArrayBuffer>
  readonly salt: Uint8Array<ArrayBuffer>
}

globalThis.onmessage = async ({ data }: MessageEvent<Request>) => {
  try {
    const scalar = await deriveScalar(data.password, data.salt)
    globalThis.postMessage(scalar, { transfer: [scalar.buffer] })
  } catch {
    // Library diagnostics must not cross the credential boundary.
    globalThis.postMessage(null)
  } finally {
    data.password.fill(0)
  }
}
