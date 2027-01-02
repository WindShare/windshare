// A successful static /p response says nothing about WebSocket routing. Check
// both browser origins and native ingress without registering or joining a slot.
import { readFile } from 'node:fs/promises';

const release = process.argv[2] ?? new URL('../../../deploy/network/release.json', import.meta.url);
const { link_host, backup_entry, pairing_url } = JSON.parse(await readFile(release, 'utf8'));
const timeoutMs = 10_000;

async function check(role, frontend) {
  const url = new URL(pairing_url + '/' + role);
  url.protocol = url.protocol.replace('http', 'ws');
  const origin = frontend ? new URL(frontend).origin : undefined;
  const socket = new WebSocket(url, { headers: origin ? { Origin: origin } : {} });
  const result = await new Promise(resolve => {
    const timer = setTimeout(() => resolve('timeout'), timeoutMs);
    socket.onopen = () => { clearTimeout(timer); resolve('open'); };
    socket.onerror = () => { clearTimeout(timer); resolve('failed'); };
  });
  socket.close();
  console.log(JSON.stringify({ event: 'pairing_ingress', role, origin, result }));
  if (result !== 'open') process.exitCode = 1;
}

await check('join', link_host);
await check('join', backup_entry);
await check('sender');
