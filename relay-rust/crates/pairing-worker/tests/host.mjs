import Worker, { PairingObject } from '../entry.mjs';

export default Worker;

export class FailedAttachment extends PairingObject {
  socket(id) {
    const ws = super.socket(id);
    if (!ws) return ws;
    // Simulate the platform losing a live socket while its new reservation
    // is being persisted. The initial upgrade itself must still succeed.
    if (ws.deserializeAttachment() && !this.failed) {
      this.failed = true;
      return undefined;
    }
    return ws;
  }
}

export class MissingAttachment extends PairingObject {
  async webSocketMessage(ws, data) {
    // Keep the immutable tag but remove the socket's authority. A subsequent
    // wake must detach its active lease until a fresh connection resumes it.
    if (new Uint8Array(data)[1] === 3) {
      ws.serializeAttachment(null);
      this.kernel.free();
      this.kernel = undefined;
    }
    return super.webSocketMessage(ws, data);
  }
}

// Reconstruct the kernel over real SQLite rows and hibernating sockets on
// every event. No test control is exposed by the production Worker.
export class ColdPairing extends PairingObject {
  async run(...args) {
    this.kernel?.free();
    this.kernel = undefined;
    return super.run(...args);
  }
}

export class FailedCommit extends PairingObject {
  async wake(now) {
    await super.wake(now);
    // Fail the activation after the lease write. A resumed connection
    // must see neither the update nor a new live lease.
    const commit = this.store.commit.bind(this.store);
    this.store.commit = (at, effects) => {
      if (effects.frames.some(([, bytes]) => bytes[1] === 0x42)) {
        effects.limits.push(['invalid', at, null]);
      }
      return commit(at, effects);
    };
  }
}
