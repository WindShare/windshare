import { basename, dirname, join } from 'node:path';

// Miniflare resets its counters on wall-clock boundaries, even between two
// consecutive fetches. Keep one window per fixture for the selected bindings.
export function withRateLimitWindow(modules, budgets) {
  if (!budgets) return modules;
  const entry = modules[0].path;
  const source = JSON.stringify('./' + basename(entry));
  const window = { type: 'ESModule', path: join(dirname(entry), 'rate-limit-window.mjs'), contents: `
    import Worker from ${source};
    export * from ${source};

    // Entrypoints are constructed per request. The isolate owns the counters.
    const limits = Object.entries(${JSON.stringify(budgets)}).map(([name, capacity]) => {
      const used = new Map();
      return [name, async ({ key }) => {
        const count = used.get(key) ?? 0;
        if (count >= capacity) return { success: false };
        used.set(key, count + 1);
        return { success: true };
      }];
    });

    export default class extends Worker {
      constructor(ctx, env) {
        const scoped = Object.create(env);
        for (const [name, limit] of limits) {
          // workers-rs checks the binding's runtime type before calling limit().
          scoped[name] = Object.assign(Object.create(env[name]), { limit });
        }
        super(ctx, scoped);
      }
    }
  ` };
  return [window, ...modules];
}
