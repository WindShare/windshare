import assert from 'node:assert/strict';

export async function connect(fetch, path, headers = {}) {
  const response = await fetch(path, headers);
  assert.equal(response.status, 101);
  const ws = response.webSocket;
  ws.accept();
  return ws;
}

function read(ws) {
  return new Promise((resolve, reject) => {
    const message = event => { cleanup(); resolve(Buffer.from(event.data)); };
    const close = () => { cleanup(); reject(new Error('closed before frame')); };
    function cleanup() {
      ws.removeEventListener('message', message);
      ws.removeEventListener('close', close);
    }
    ws.addEventListener('message', message);
    ws.addEventListener('close', close);
  });
}

export function exchange(ws, bytes, target = ws) {
  const result = read(target);
  ws.send(Uint8Array.from(bytes));
  return result;
}
