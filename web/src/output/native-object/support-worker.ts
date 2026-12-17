import type { NativeSupportProbeResult } from './contracts'
import { runNativeSupportProbe } from './support-probe'

// Probe in the same Dedicated Worker context that owns production sync handles.
const scope = globalThis as unknown as {
  postMessage(result: NativeSupportProbeResult): void
}

void runNativeSupportProbe().then(
  result => scope.postMessage(result),
  () => scope.postMessage({ kind: 'unsupported', stage: 'worker', errorClass: 'unclassified' }),
)

export {}
