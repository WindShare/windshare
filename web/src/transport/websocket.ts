export const WEBSOCKET_OPEN = 1
export const WEBSOCKET_CLOSING = 2
export const WEBSOCKET_CLOSED = 3

export interface WebSocketPort {
  binaryType: BinaryType
  readonly readyState: number
  readonly bufferedAmount: number
  send(data: ArrayBufferView<ArrayBuffer>): void
  close(code?: number, reason?: string): void
  addEventListener<K extends keyof WebSocketEventMap>(
    type: K,
    listener: (event: WebSocketEventMap[K]) => void,
    options?: AddEventListenerOptions,
  ): void
  removeEventListener<K extends keyof WebSocketEventMap>(
    type: K,
    listener: (event: WebSocketEventMap[K]) => void,
  ): void
}

export type WebSocketFactory = (endpoint: string) => WebSocketPort
