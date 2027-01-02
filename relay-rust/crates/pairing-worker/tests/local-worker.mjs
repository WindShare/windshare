import { fileURLToPath } from 'node:url';
import { Miniflare, convertV4MiniflareOptions } from 'miniflare';
import { unstable_readConfig } from 'wrangler';

const root = fileURLToPath(new URL('../../', import.meta.url));
export const config = unstable_readConfig({ config: root + 'pairing-worker/wrangler.toml' });
const burst = config.ratelimits.find(limit => limit.name === 'PAIRING_BURSTS');

export function localPairing(t, { className = 'PairingObject', bindings = {}, entry = [] } = {}) {
  const module = (path, type = 'ESModule') => ({ type, path: root + path });
  const mf = new Miniflare(convertV4MiniflareOptions({
    modulesRoot: root, compatibilityDate: config.compatibility_date,
    compatibilityFlags: config.compatibility_flags,
    modules: [
      ...entry.map(path => module(path)),
      ...(className !== 'PairingObject' ? [module('pairing-worker/tests/host.mjs')] : []),
      module('pairing-worker/entry.mjs'), module('pairing-worker/build/index.js'),
      module('pairing-worker/build/index_bg.wasm', 'CompiledWasm'),
      module('pairing-cloudflare/object.mjs'), module('pairing-cloudflare/storage.mjs'),
    ],
    bindings: { ...config.vars, ...bindings },
    ratelimits: { PAIRING_BURSTS: { namespace_id: burst.namespace_id, simple: burst.simple } },
    durableObjects: { PAIRING: { className, useSQLite: true } },
  }));
  t.after(() => mf.dispose());
  return mf;
}
