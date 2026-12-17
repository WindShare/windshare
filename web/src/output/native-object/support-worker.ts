import { runNativeSupportProbe } from './support-probe'

// Probe in the same Dedicated Worker context that owns production sync handles.
const scope = globalThis as unknown as {
  postMessage(supported: boolean): void
}

void runNativeSupportProbe().then(
  supported => scope.postMessage(supported),
  () => scope.postMessage(false),
)

export {}
