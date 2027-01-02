// Local-only fault injection. Production entrypoints never import this module.
import { DurableObject } from 'cloudflare:workers';
import { AccessObject as RustAccess, ShareRelayObject as RustShare } from '../build/index.js';
import { PairingObject as Pickup } from '../entry.mjs';
export { default } from '../entry.mjs';

// Exercise eviction with real SQLite rows and socket attachments. The clock
// is advanced by the test over the private binding, never by an edge request.
export class PairingObject extends Pickup {
  async fetch(request) {
    if (new URL(request.url).pathname === '/__test/now') {
      await this.lastMessage;
      const { now } = await request.json();
      Date.now = () => now;
      this.kernel?.free();
      this.kernel = undefined;
      return new Response('ok');
    }
    return super.fetch(request);
  }
  webSocketMessage(...args) {
    this.lastMessage = super.webSocketMessage(...args);
    return this.lastMessage;
  }
}

export class AccessObject extends DurableObject {
  constructor(ctx, env) {
    super(ctx, env);
    // Keep the quota scenario in the same UTC hour across Worker restarts.
    if (env.TURN_TEST_TIME) Date.now = () => env.TURN_TEST_TIME;
    this.ddlCount = 0;
    const self = this;
    const wrapSql = sql => new Proxy(sql, {
      get(target, prop) {
        if (prop === 'exec') {
          return (query, ...bindings) => {
            if (/^\s*CREATE\s+(?:TABLE|INDEX)\b/i.test(String(query))) {
              self.ddlCount += 1;
            }
            return target.exec(query, ...bindings);
          };
        }
        const value = Reflect.get(target, prop, target);
        return typeof value === 'function' ? value.bind(target) : value;
      },
    });
    const wrapStorage = storage => new Proxy(storage, {
      get(target, prop) {
        if (prop === 'sql') return wrapSql(target.sql);
        const value = Reflect.get(target, prop, target);
        return typeof value === 'function' ? value.bind(target) : value;
      },
    });
    const wrappedCtx = new Proxy(ctx, {
      get(target, prop) {
        if (prop === 'storage') return wrapStorage(target.storage);
        const value = Reflect.get(target, prop, target);
        return typeof value === 'function' ? value.bind(target) : value;
      },
    });
    this.rust = new RustAccess(wrappedCtx, env);
    this.fetches = 0;
  }
  async fetch(request) {
    const path = new URL(request.url).pathname;
    if (path === '/__test/expired') {
      return Response.json(this.ctx.storage.sql.exec(
        'SELECT count(*) AS count FROM access_entries WHERE expires <= ?', Date.now()).one());
    }
    if (path === '/__test/changes') {
      return Response.json({ ...this.ctx.storage.sql.exec('SELECT total_changes() AS changes').one(), alarm:await this.ctx.storage.getAlarm() });
    }
    if (path === '/__test/fetches') {
      return Response.json({ fetches: this.fetches });
    }
    if (path === '/__test/schema-audit' && request.method === 'GET') {
      const indexes = [...this.ctx.storage.sql.exec(
        "SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'access_entries' AND name NOT LIKE 'sqlite_autoindex_%' ORDER BY name",
      )].map(row => row.name);
      return Response.json({ indexes, ddlCount: this.ddlCount });
    }
    if (path === '/__test/registrations') {
      return Response.json([...this.ctx.storage.sql.exec(
        'SELECT credential,share,generation FROM credential_shares ORDER BY share,credential')]);
    }
    if (path === '/__test/hold-retirement') {
      this.holdRetirement = true;
      return new Response('ok');
    }
    if (path === '/internal/retire' && this.holdRetirement) {
      this.held = await request.json();
      return new Response('injected failure', { status: 503 });
    }
    if (path === '/__test/held') return Response.json(this.held ?? null);
    if (path === '/__test/queue') {
      return Response.json([...this.ctx.storage.sql.exec(
        'SELECT credential,share,next_attempt FROM termination_queue ORDER BY next_attempt,credential,share')]);
    }
    if (path === '/__test/alarm') {
      await this.ctx.storage.deleteAlarm();
      return this.rust.alarm();
    }
    if (path === '/__test/now' && request.method === 'POST') {
      const { now } = await request.json();
      Date.now = () => now;
      return new Response('ok');
    }
    if (path === '/__test/access-entries' && request.method === 'POST') {
      const entries = await request.json();
      this.ctx.storage.transactionSync(() => {
        for (const { key, value, expires = null } of entries) {
          this.ctx.storage.sql.exec('INSERT INTO access_entries (key,value,expires) VALUES (?,?,?)', key, JSON.stringify(value), expires);
        }
      });
      return new Response('ok');
    }
    this.fetches++;
    return this.rust.fetch(request);
  }
  // The test advances delivery explicitly, without wall-clock sleeps.
  async alarm() {}
}

export class ShareRelayObject extends DurableObject {
  constructor(ctx, env) { super(ctx, env); this.rust = new RustShare(ctx, env); }
  async fetch(request) {
    const path = new URL(request.url).pathname;
    if (path === '/__test/alarm') {
      await this.ctx.storage.deleteAlarm();
      return this.rust.alarm();
    }
    if (path === '/__test/share-storage') {
      const initialized = [...this.ctx.storage.sql.exec(
        "SELECT 1 FROM sqlite_schema WHERE type='table' AND name='relay_lifecycle'")].length !== 0;
      const fences = initialized ? this.ctx.storage.sql.exec(
        "SELECT count(*) AS count FROM relay_lifecycle WHERE key LIKE 'access-stop:%'").one().count : 0;
      return Response.json({ initialized, alarm: await this.ctx.storage.getAlarm(), fences });
    }
    if (path === '/__test/fail-termination') {
      await this.ctx.storage.put('fail_termination', true);
      return new Response('ok');
    }
    if (path === '/internal/terminate' && await this.ctx.storage.get('fail_termination')) {
      return new Response('injected target failure', { status: 503 });
    }
    const response = await this.rust.fetch(request);
    if (response.status === 400) console.error(JSON.stringify({ event: 'test_route_refused', endpoint: request.url, reason: await response.clone().text() }));
    return response;
  }
  alarm(...args) { return this.rust.alarm(...args); }
  webSocketMessage(...args) { return this.rust.webSocketMessage(...args); }
  webSocketClose(...args) { return this.rust.webSocketClose(...args); }
  webSocketError(...args) { return this.rust.webSocketError(...args); }
}
