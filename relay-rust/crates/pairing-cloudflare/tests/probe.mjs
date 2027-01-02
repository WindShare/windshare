// Imported only by disposable deployments. Never expose these routes in either production entry.
const CONTROL = '/__test/pickup/';

export const probeWorker = (Worker, shardName) => class PickupProbe extends Worker {
  async fetch(request) {
    const path = new URL(request.url).pathname;
    if (!path.startsWith(CONTROL)) return super.fetch(request);
    if (request.method !== 'POST' || !this.env.PICKUP_PROBE_SECRET ||
        request.headers.get('Authorization') !== 'Bearer ' + this.env.PICKUP_PROBE_SECRET) {
      return new Response(null, { status: 404 });
    }
    const shard = this.env.PAIRING.getByName(shardName);
    // Keep the control secret out of the object and its diagnostics.
    return shard.fetch('https://probe' + path, { method: 'POST' });
  }
};

export const probeShard = Pairing => class PairingObject extends Pairing {
  constructor(ctx, env) {
    super(ctx, env);
    this.boot = crypto.randomUUID();
    this.sql = ctx.storage.sql;
    this.sql.exec(`CREATE TABLE IF NOT EXISTS probe (
      id INTEGER PRIMARY KEY, restores INTEGER, changes INTEGER, paused INTEGER)`);
    this.sql.exec('INSERT OR IGNORE INTO probe VALUES(1,0,0,0)');
    this.previous = this.changes();
  }

  changes() {
    return this.sql.exec('SELECT total_changes() AS n').one().n;
  }

  publish(effects) {
    // Count application row changes at the committed transition boundary.
    // Exclude this probe's writes. These are not billable units or index writes.
    const changes = this.changes() - this.previous;
    const restored = effects.report?.restored_sockets > 0 ? 1 : 0;
    if (changes || restored) {
      this.sql.exec('UPDATE probe SET changes=changes+?, restores=restores+?', changes, restored);
      this.previous = this.changes();
    }
    super.publish(effects);
  }

  async fetch(request) {
    const path = new URL(request.url).pathname;
    const { restores, changes, paused } = this.sql.exec('SELECT * FROM probe').one();
    if (path === CONTROL + 'status') {
      return Response.json({ boot: this.boot, restores, changes, paused });
    }
    if (path === CONTROL + 'reset') {
      await this.ctx.storage.sync();
      this.ctx.abort('pickup smoke interrupted the shard', { retryAlarm: false });
    }
    if (path === CONTROL + 'pause') {
      this.sql.exec('UPDATE probe SET paused=1');
      this.previous = this.changes();
      for (const socket of this.ctx.getWebSockets()) socket.close(4000);
      return new Response(null, { status: 204 });
    }
    if (paused) return new Response(null, { status: 503 });
    return super.fetch(request);
  }
};
