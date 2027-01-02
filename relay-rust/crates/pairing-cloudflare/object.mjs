import { DurableObject } from 'cloudflare:workers';
import { Store } from './storage.mjs';

const ADMISSION = 'X-Windshare-Pairing';
const RETRY_MS = 1000;
const trace = (event, fields) => console.log(JSON.stringify({ event, ...fields }));

function close(ws, code = 1000) {
  if (ws?.readyState === WebSocket.OPEN) ws.close(code);
}

function identity(ctx, ws) {
  const tags = ctx.getTags(ws);
  const id = Number(tags[0]);
  return tags.length === 1 && Number.isSafeInteger(id) && id > 0 && String(id) === tags[0] ? id : null;
}

function inventory(ctx) {
  const sockets = [];
  for (const ws of ctx.getWebSockets()) {
    if (ws.readyState !== WebSocket.OPEN) continue;
    const id = identity(ctx, ws);
    if (id === null) {
      close(ws, 1011);
      continue;
    }
    let attachment;
    try { attachment = ws.deserializeAttachment(); } catch { /* Reconcile as missing. */ }
    sockets.push([id, attachment instanceof Uint8Array ? attachment : null]);
  }
  return sockets;
}

export function pairingObject(createKernel, verifyDevice) {
  return class extends DurableObject {
    refreshing = new Set();

    socket(id) {
      return this.ctx.getWebSockets(String(id)).find(ws => ws.readyState === WebSocket.OPEN);
    }

    async wake(now) {
      this.store = new Store(this.ctx.storage);
      this.store.alarm = await this.ctx.storage.getAlarm();
      this.kernel = createKernel();
      const effects = this.kernel.restore(BigInt(now), this.store.inventory(now, inventory(this.ctx)));
      await this.store.commit(now, effects);
      this.publish(effects);
      trace('pairing_restored', effects.report);
    }

    publish(effects) {
      for (const [id, bytes] of effects.attachments) {
        const ws = this.socket(id);
        try {
          if (!ws) throw new Error('socket unavailable');
          ws.serializeAttachment(bytes);
        } catch {
          // Do not start a handshake on the sender if we cannot recover
          // its receiver. Reconcile the committed route on the next wake.
          close(ws, 1011);
          trace('pairing_attachment_failed', { id });
          throw new Error('attachment unavailable');
        }
      }
      // Refusals and departure notices must precede any terminal close.
      for (const [id, bytes, decision] of effects.frames) {
        const ws = this.socket(id);
        if (!ws) continue;
        trace('pairing_dispatch', { id, decision });
        try { ws.send(bytes); } catch {
          close(ws, 1011);
          trace('pairing_write_failed', { id });
        }
      }
      for (const id of effects.closes) close(this.socket(id));
    }

    accept(id) {
      const [client, server] = Object.values(new WebSocketPair());
      this.ctx.acceptWebSocket(server, [String(id)]);
      trace('pairing_opened', { id });
      return new Response(null, { status: 101, webSocket: client });
    }

    async refresh(id, credential) {
      if (this.refreshing.has(id)) return;
      this.refreshing.add(id);
      try {
        const grant = await verifyDevice(this.env, credential);
        trace('pairing_device_checked', { id, active: !!grant });
        await this.run('refresh', this.socket(id), () =>
          grant ? { Refresh: [id, grant] } : { Disconnect: id });
      } catch {
        // A temporary outage grants no extension. A later renewal may retry.
        trace('pairing_device_check_failed', { id });
      } finally {
        this.refreshing.delete(id);
      }
    }

    async run(operation, ws, transition) {
      // SQLite, the kernel and attachments form a single serialized event.
      // A failed commit invalidates all speculative in-memory changes.
      let refresh;
      const result = await this.ctx.blockConcurrencyWhile(async () => {
        try {
          if (!this.kernel) {
            await this.wake(Date.now());
            // Restore already reaps expired sockets, attempts and leases.
            if (operation === 'alarm') return;
          }
          const now = Date.now();
          const input = transition();
          if (!input) return;
          const effects = this.kernel.apply(BigInt(now), input);
          await this.store.commit(now, effects);
          if (effects.upgrade?.Err) {
            // Even a rejected upgrade may have reaped an expired sender.
            this.publish(effects);
            trace('pairing_denied', { operation, status: effects.upgrade.Err });
            if (effects.upgrade.Err === 409) {
              return new Response('generation_mismatch', {
                status: 409, headers: { 'X-Windshare-Error': 'generation_mismatch' },
              });
            }
            return new Response('unavailable', { status: effects.upgrade.Err });
          }
          if (effects.generation) trace('pairing_generation_advanced', { id: effects.upgrade.Ok });
          const response = effects.upgrade ? this.accept(effects.upgrade.Ok) : undefined;
          this.publish(effects);
          refresh = effects.refresh;
          return response;
        } catch {
          this.kernel?.free();
          this.kernel = undefined;
          trace('pairing_transition_failed', { operation });
          close(ws, 1011);
          // Use platform backoff on repeated recovery failures. Re-arming
          // every second on corrupt storage would keep the object hot forever.
          if (operation === 'alarm') return false;
          await this.ctx.storage.setAlarm(Date.now() + RETRY_MS);
          if (operation === 'open') return new Response('unavailable', { status: 503 });
        }
      });
      // A slow authority must never serialize unrelated pickups behind it.
      if (refresh) await this.refresh(...refresh);
      return result;
    }

    fetch(request) {
      return this.run('open', null, () => ({
        Open: [this.store.nextSocket(), request.headers.get(ADMISSION)],
      }));
    }

    webSocketMessage(ws, message) {
      return this.run('message', ws, () => {
        const id = identity(this.ctx, ws);
        if (id === null) {
          close(ws, 1011);
          return null;
        }
        // Bound the JS buffer before copying anything into Wasm memory.
        const valid = message instanceof ArrayBuffer && message.byteLength <= this.kernel.max_message;
        return valid ? { Message: [id, new Uint8Array(message)] } : { Disconnect: id };
      });
    }

    webSocketClose(ws) {
      return this.run('close', ws, () => {
        const id = identity(this.ctx, ws);
        return id === null ? null : { Disconnect: id };
      });
    }

    webSocketError(ws) { return this.webSocketClose(ws); }

    async alarm() {
      const result = await this.run('alarm', null, () => {
        this.store.alarm = undefined;
        return 'Alarm';
      });
      if (result === false) throw new Error('pairing alarm failed');
    }
  };
}
