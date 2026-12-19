import type { NativeReply, NativeRequest } from './contracts'
import { createNativeObjectWorkerHandler } from './worker-runtime'

// This module is loaded only by a Dedicated Worker: exclusive ownership avoids
// accidental independent flush/close cuts from concurrent receiving connections.
const scope = globalThis as unknown as {
  onmessage: ((event: MessageEvent<NativeRequest>) => void) | null
  postMessage(reply: NativeReply): void
}
const handleRequest = createNativeObjectWorkerHandler({
  postMessage: reply => scope.postMessage(reply),
})
scope.onmessage = event => {
  void handleRequest(event.data)
}
