import RustWorker, { PairingKernel } from './build/index.js';
import { pairingObject } from '../pairing-cloudflare/object.mjs';
export { ShareRelayObject, AccessObject } from './build/index.js';

async function verifyDevice(env, credential) {
  const access = env.ACCESS.getByName('authority');
  const response = await access.fetch('https://access/internal/authorize-pairing', {
    method: 'POST', body: JSON.stringify({ Renew: credential }),
  });
  if (response.status === 403) return null;
  if (!response.ok) throw new Error('device check unavailable');
  return response.json();
}

export const PairingObject = pairingObject(PairingKernel.restricted, verifyDevice);

export default class RelayEntrypoint extends RustWorker {
  async fetch(request) {
    const url = new URL(request.url);
    if (url.origin === this.env.CONSOLE_ORIGIN || url.pathname === '/.well-known/windshare' || url.pathname.startsWith('/v2/')) {
      return super.fetch(request);
    }
    if (url.pathname.startsWith('/api/') || url.pathname.startsWith('/internal/')) return new Response('not found', { status: 404 });
    if (this.env.ASSETS && request.method === 'GET') return this.env.ASSETS.fetch(request);
    return new Response('WindShare relay', { status: 404 });
  }
}
