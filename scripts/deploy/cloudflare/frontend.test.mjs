import assert from 'node:assert/strict';
import { test } from 'node:test';
import { frontendConfig } from './configuration.mjs';
import { STATE_BINDING } from './deployment.mjs';
import { deployFrontend, readFrontendInputs } from './frontend.mjs';
import { planAutomaticDeployment } from './publication.mjs';

const inputs = readFrontendInputs({ CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32), CLOUDFLARE_WORKER_NAME: 'official-web' });
function cloud() {
  let settings = null;
  return { subdomain: async () => 'account', settings: async () => settings,
    route: async () => ({ enabled: true, previews_enabled: false }),
    retain: (state, kv = state.directory) => {
      settings = {
        bindings: [
          { name: STATE_BINDING, type: 'plain_text', text: JSON.stringify(state) },
          ...(kv ? [{ name: 'DIRECTORY', type: 'kv_namespace', namespace_id: kv }] : []),
        ],
      };
    },
  };
}
test('frontend creates and updates without credentials, namespaces or TURN', async () => {
  const cloudflare = cloud();
  const deploy = async plan => cloudflare.retain(plan.state);
  const first = await deployFrontend({ inputs, cloudflare, deploy });
  const next = await deployFrontend({ inputs, cloudflare, deploy });
  assert.equal(first.kind, 'create');
  assert.equal(next.kind, 'update');
  assert.equal(next.state.deploymentId, first.state.deploymentId);
  const config = frontendConfig(inputs);
  assert.equal(config.durable_objects, undefined);
  assert.equal(config.build, undefined);
  assert.equal(config.assets.binding, 'ASSETS');
  assert.deepEqual(config.assets.run_worker_first, ['/.well-known/windshare-network', '/get-wind.sh', '/downloads/*', '!/downloads/manifest.json']);
});
test('frontend release checks include live routing and require no console or TURN', async () => {
  const cloudflare = cloud();
  const client = name => { assert.equal(name, inputs.workerName); return cloudflare; };
  await deployFrontend({ inputs, cloudflare, deploy: async plan => cloudflare.retain(plan.state) });
  const plan = message => planAutomaticDeployment({ mode: 'frontend', inputs, client, message });
  cloudflare.activeDeployment = async () => ({ kind: 'split-traffic' });
  for (const message of ['verified', undefined]) {
    assert.deepEqual(await plan(message), { kind: 'deferred', reason: 'worker_split_traffic' });
  }
  cloudflare.activeDeployment = async () => ({ kind: 'single', releaseIdentity: async () => ({ kind: 'unmarked' }) });
  assert.deepEqual(await plan('verified'), { kind: 'publish', reason: 'release_unmarked' });
  cloudflare.activeDeployment = async () => ({
    kind: 'single', releaseIdentity: async () => ({ kind: 'marked', message: 'verified' }),
  });
  assert.equal((await plan('verified')).kind, 'unchanged');
  cloudflare.route = async () => ({ enabled: false, previews_enabled: false });
  assert.deepEqual(await plan('verified'), { kind: 'publish', reason: 'workers_dev_route_pending' });
});
test('frontend rejects existing relay storage and unrelated Workers before upload', async () => {
  for (const settings of [{ bindings: [{ type: 'durable_object_namespace' }] }, { bindings: [] }]) {
    const cloudflare = { ...cloud(), settings: async () => settings };
    await assert.rejects(deployFrontend({ inputs, cloudflare, deploy: () => assert.fail('must not upload') }));
  }
});
test('validated SaaS can attach to an owned frontend without moving either established domain', async () => {
  const primary = readFrontendInputs({ CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32), CLOUDFLARE_WORKER_NAME: 'official-web',
    CLOUDFLARE_ZONE_ID: 'b'.repeat(32), CLOUDFLARE_FRONTEND_DOMAIN: 'windshare.cc' });
  const linked = { ...primary, route: { ...primary.route, saasHostname: 'ws.ourworld.top' } };
  let attached = false;
  const cloudflare = { ...cloud(),
    zone: async () => ({ id: primary.route.zoneId, account: { id: primary.accountId }, name: 'windshare.cc', status: 'active' }),
    domains: async () => [{ hostname: primary.route.hostname, zone_id: primary.route.zoneId,
      service: primary.workerName, environment: 'production', enabled: true, previews_enabled: false }],
    route: async () => ({ enabled: false, previews_enabled: false }),
    customHostnames: async (_, hostname) => [{ hostname, status: 'active', ssl: { status: 'active' } }],
    workerRoutes: async () => attached ? [{ pattern: 'ws.ourworld.top/*', script: primary.workerName }] : [],
  };
  const deploy = async plan => { cloudflare.retain(plan.state); attached = !!plan.state.route.saasHostname; };
  const initial = await deployFrontend({ inputs: primary, cloudflare, deploy });
  const upgraded = await deployFrontend({ inputs: linked, cloudflare, deploy });
  assert.equal(upgraded.state.deploymentId, initial.state.deploymentId);
  assert.deepEqual(upgraded.state.route, linked.route);
  await assert.rejects(deployFrontend({ inputs: primary, cloudflare, deploy: () => assert.fail('must retain link host') }), /not this frontend/);
  const moved = { ...linked, route: { ...linked.route, saasHostname: 'other.ourworld.top' } };
  await assert.rejects(deployFrontend({ inputs: moved, cloudflare, deploy: () => assert.fail('must not rebind link host') }), /not this frontend/);
});
test('SaaS link hostname requires validated TLS and refuses another Worker route', async () => {
  const inputs = readFrontendInputs({ CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32), CLOUDFLARE_WORKER_NAME: 'official-web',
    CLOUDFLARE_ZONE_ID: 'b'.repeat(32), CLOUDFLARE_FRONTEND_DOMAIN: 'windshare.cc', CLOUDFLARE_FRONTEND_SAAS_HOST: 'ws.ourworld.top' });
  let active = false;
  const cloudflare = { ...cloud(),
    zone: async () => ({ id: inputs.route.zoneId, account: { id: inputs.accountId }, name: 'windshare.cc', status: 'active' }),
    domains: async () => [],
    customHostnames: async () => [{ hostname: 'ws.ourworld.top', status: 'active', ssl: { status: active ? 'active' : 'pending_validation' } }],
    workerRoutes: async () => [{ pattern: 'ws.ourworld.top/*', script: 'unrelated-worker' }],
  };
  const deploy = () => assert.fail('must not replace another route');
  await assert.rejects(deployFrontend({ inputs, cloudflare, deploy }), /certificate validation/);
  active = true;
  await assert.rejects(deployFrontend({ inputs, cloudflare, deploy }), /route must belong/);
  assert.deepEqual(frontendConfig(inputs).routes[1], { pattern: 'ws.ourworld.top/*', zone_id: inputs.route.zoneId });
});
test('frontend post-deploy verification retries stale state and lagging SaaS routes', async () => {
  const primary = readFrontendInputs({ CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32), CLOUDFLARE_WORKER_NAME: 'official-web',
    CLOUDFLARE_ZONE_ID: 'b'.repeat(32), CLOUDFLARE_FRONTEND_DOMAIN: 'windshare.cc' });
  const linked = { ...primary, route: { ...primary.route, saasHostname: 'ws.ourworld.top' } };
  const base = cloud();
  let previousSettings = null, deployed = false, postSettingsCalls = 0, postRouteCalls = 0;
  const waits = [], events = [];
  const cloudflare = { ...base,
    settings: async () => {
      if (deployed) {
        postSettingsCalls++;
        if (postSettingsCalls === 1) return { bindings: [] };
        if (postSettingsCalls === 2) return previousSettings;
      }
      return base.settings();
    },
    zone: async () => ({ id: primary.route.zoneId, account: { id: primary.accountId }, name: 'windshare.cc', status: 'active' }),
    domains: async () => [{ hostname: primary.route.hostname, zone_id: primary.route.zoneId,
      service: primary.workerName, environment: 'production', enabled: true, previews_enabled: false }],
    route: async () => ({ enabled: false, previews_enabled: false }),
    customHostnames: async (_, hostname) => [{ hostname, status: 'active', ssl: { status: 'active' } }],
    workerRoutes: async () => {
      if (!deployed) return [];
      return ++postRouteCalls === 1 ? [] : [{ pattern: 'ws.ourworld.top/*', script: primary.workerName }];
    },
  };
  await deployFrontend({ inputs: primary, cloudflare, deploy: async plan => base.retain(plan.state) });
  previousSettings = await base.settings();
  const upgraded = await deployFrontend({
    inputs: linked, cloudflare,
    deploy: async plan => { deployed = true; base.retain(plan.state); },
    log: (event, fields) => events.push({ event, ...fields }),
    wait: async ms => waits.push(ms),
    verificationDelaysMs: [10, 20, 40],
  });
  assert.deepEqual(upgraded.state.route, linked.route);
  assert.deepEqual(waits, [10, 20, 10]);
  assert.deepEqual(events.filter(e => e.event === 'deployment_verification_retry').map(e => e.reason), [
    'missing_binding:WINDSHARE_DEPLOYMENT',
    'stale_frontend_state',
    'saas_route_pending',
  ]);
});
test('frontend inputs normalize optional KV bindings and reject malformed IDs', () => {
  const account = { CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32), CLOUDFLARE_WORKER_NAME: 'official-web' };
  assert.equal(readFrontendInputs({ ...account, DIRECTORY_KV_ID: ' ' }).directory, undefined);
  assert.equal(readFrontendInputs({ ...account, DIRECTORY_KV_ID: ' ' + 'c'.repeat(32) + ' ' }).directory, 'c'.repeat(32));
  assert.throws(() => readFrontendInputs({ ...account, DIRECTORY_KV_ID: 'oops' }), /KV/);
});
test('frontend updates converge directory KV attachment, rotation, and removal', async () => {
  const account = { CLOUDFLARE_ACCOUNT_ID: 'a'.repeat(32), CLOUDFLARE_WORKER_NAME: 'official-web' };
  const firstKv = 'c'.repeat(32);
  const rotatedKv = 'd'.repeat(32);
  const plain = readFrontendInputs(account);
  const attached = readFrontendInputs({ ...account, DIRECTORY_KV_ID: firstKv });
  const rotated = readFrontendInputs({ ...account, DIRECTORY_KV_ID: rotatedKv });
  const base = cloud();
  const events = [];
  let pendingSettings = [];
  const cloudflare = {
    ...base,
    settings: async () => pendingSettings.length > 0 ? pendingSettings.shift() : base.settings(),
  };
  const initial = await deployFrontend({ inputs: plain, cloudflare, deploy: async plan => base.retain(plan.state) });
  const priorSettings = await base.settings();

  const upgraded = await deployFrontend({
    inputs: attached, cloudflare,
    deploy: async plan => {
      // Simulate Cloudflare returning stale state, then updated state without the KV binding yet.
      pendingSettings = [
        priorSettings,
        { bindings: [{ name: STATE_BINDING, type: 'plain_text', text: JSON.stringify(plan.state) }] },
      ];
      base.retain(plan.state);
    },
    log: (event, fields) => events.push({ event, ...fields }),
    wait: async () => {},
    verificationDelaysMs: [10, 20, 40],
  });
  assert.equal(upgraded.kind, 'update');
  assert.equal(upgraded.state.deploymentId, initial.state.deploymentId);
  assert.equal(upgraded.state.directory, firstKv);
  assert.deepEqual(events.filter(e => e.event === 'deployment_verification_retry').map(e => e.reason), [
    'stale_frontend_state',
    'missing_binding:DIRECTORY',
  ]);

  const moved = await deployFrontend({
    inputs: rotated, cloudflare,
    deploy: async plan => {
      pendingSettings = [
        { bindings: [{ name: STATE_BINDING, type: 'plain_text', text: JSON.stringify(plan.state) },
          { name: 'DIRECTORY', type: 'kv_namespace', namespace_id: firstKv }] },
      ];
      base.retain(plan.state);
    },
    log: (event, fields) => events.push({ event, ...fields }),
    wait: async () => {},
    verificationDelaysMs: [10, 20],
  });
  assert.equal(moved.state.directory, rotatedKv);
  assert.equal(events.filter(e => e.event === 'deployment_verification_retry').at(-1)?.reason, 'directory_binding_pending');

  const detached = await deployFrontend({
    inputs: plain, cloudflare,
    deploy: async plan => {
      pendingSettings = [
        { bindings: [{ name: STATE_BINDING, type: 'plain_text', text: JSON.stringify(plan.state) },
          { name: 'DIRECTORY', type: 'kv_namespace', namespace_id: rotatedKv }] },
      ];
      base.retain(plan.state);
    },
    wait: async () => {},
    verificationDelaysMs: [10, 20],
  });
  assert.equal(detached.state.directory, undefined);
});
