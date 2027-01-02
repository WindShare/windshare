// SQLite owns route and limiter history. Client frames and WebSocket
// attachments are deliberately absent from this schema.
export class Store {
  constructor(storage) {
    this.storage = storage;
    const sql = storage.sql;
    sql.exec('CREATE TABLE IF NOT EXISTS leases (slot INTEGER PRIMARY KEY, value BLOB NOT NULL) STRICT');
    sql.exec('CREATE TABLE IF NOT EXISTS limits (source TEXT PRIMARY KEY, expires INTEGER NOT NULL, value BLOB NOT NULL) STRICT');
    sql.exec('CREATE INDEX IF NOT EXISTS limit_expiry ON limits(expires)');
    sql.exec('CREATE TABLE IF NOT EXISTS sequence (singleton INTEGER PRIMARY KEY, last_id INTEGER NOT NULL) STRICT');
    sql.exec('CREATE TABLE IF NOT EXISTS trust (singleton INTEGER PRIMARY KEY, generation BLOB NOT NULL) STRICT');
    this.lastId = sql.exec('SELECT COALESCE(MAX(last_id),0) AS id FROM sequence').one().id;
    this.nextExpiry = this.firstExpiry();
  }

  firstExpiry() {
    return this.storage.sql.exec('SELECT MIN(expires) AS at FROM limits').one().at ?? Infinity;
  }

  inventory(now, sockets) {
    const sql = this.storage.sql;
    return {
      generation: sql.exec('SELECT generation FROM trust WHERE singleton=1').toArray()[0]?.generation,
      leases: Array.from(sql.exec('SELECT slot, value FROM leases').raw()),
      limits: Array.from(sql.exec('SELECT source, value FROM limits WHERE expires > ?', now).raw()),
      sockets,
    };
  }

  // A late close from before eviction must never target a new connection.
  nextSocket() {
    const id = this.lastId + 1;
    if (!Number.isSafeInteger(id)) throw new Error('socket sequence exhausted');
    return id;
  }

  async commit(now, effects) {
    const id = effects.upgrade?.Ok;
    const deadline = effects.deadline ?? Infinity;
    if (!id && !effects.generation && !effects.leases.length && !effects.limits.length && now < this.nextExpiry
        && Math.min(deadline, this.nextExpiry) >= (this.alarm ?? Infinity)) return;
    const sql = this.storage.sql;
    await this.storage.transaction(async () => {
      // The first socket using a new key and its rollback barrier commit together.
      if (effects.generation) sql.exec('INSERT OR REPLACE INTO trust VALUES (1,?)', effects.generation);
      if (id) {
        sql.exec('INSERT OR REPLACE INTO sequence VALUES (1,?)', id);
        this.lastId = id;
      }
      for (const [slot, row] of effects.leases) {
        if (row == null) sql.exec('DELETE FROM leases WHERE slot=?', slot);
        else sql.exec('INSERT OR REPLACE INTO leases VALUES(?,?)', slot, row);
      }
      for (const [source, expires, row] of effects.limits) {
        sql.exec('INSERT OR REPLACE INTO limits VALUES(?,?,?)', source, expires, row);
        this.nextExpiry = Math.min(this.nextExpiry, expires);
      }
      if (this.nextExpiry <= now) {
        sql.exec('DELETE FROM limits WHERE expires<=?', now);
        this.nextExpiry = this.firstExpiry();
      }
      // An earlier alarm is harmless. Replacing it on every renewal costs
      // another write and can postpone cleanup of an unrelated idle socket.
      const due = Math.min(deadline, this.nextExpiry);
      if (due < (this.alarm ?? Infinity)) {
        await this.storage.setAlarm(due);
        this.alarm = due;
      }
    });
    await this.storage.sync();
  }
}
