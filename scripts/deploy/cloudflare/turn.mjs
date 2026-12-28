import { CloudflareRequestError } from './cloudflare.mjs';

const SECRET = 'TURN_KEY';
const TURN_KEY_PREFIX = 'windshare-';
const TURN_KEY_ID_LENGTH = 8;
const TURN_KEY_ID_PATTERN = /^[A-Za-z0-9_-]{1,32}$/;
const HTTP_CLIENT_ERROR_MIN = 400;
const HTTP_CLIENT_ERROR_MAX = 499;
const PROVISION_WARNING = 'Managed TURN provisioning was skipped. Enable Realtime TURN for this account and grant the API token Account / Cloudflare Realtime / Edit, or set CLOUDFLARE_TURN_ENABLED=false.';
const CLEANUP_WARNING = 'Managed TURN cleanup is incomplete. Check the Worker secret binding and the deployment-owned TURN key.';

// Controlled diagnostic error whose message never contains API bodies or secrets,
// so catch handlers can surface actionable failure context in CI logs and summaries.
class TurnProvisionError extends Error {}

function safeDiagnostic(error) {
  if (error instanceof CloudflareRequestError || error instanceof TurnProvisionError) {
    return ' ' + error.message;
  }
  return '';
}

function isDefinitivePutSecretRejection(error) {
  return error instanceof CloudflareRequestError
    && error.status >= HTTP_CLIENT_ERROR_MIN
    && error.status <= HTTP_CLIENT_ERROR_MAX;
}

export function parseCreatedTURNKey(created, expectedName) {
  const uid = typeof created?.uid === 'string' && TURN_KEY_ID_PATTERN.test(created.uid) ? created.uid : null;
  const secret = typeof created?.secret === 'string' && created.secret.trim().length > 0 ? created.secret : null;
  const invalid = [];
  if (!uid) invalid.push('uid');
  if (!secret) invalid.push('secret');
  if (invalid.length > 0) {
    throw new TurnProvisionError(`Cloudflare returned a TURN key response with missing or invalid ${invalid.join(' and ')}.`);
  }
  if (created.name !== undefined && created.name !== expectedName) {
    throw new TurnProvisionError('Cloudflare returned a TURN key with an unexpected name.');
  }
  return { uid, secret };
}

async function rollbackTURNKey(client, uid, log) {
  try {
    await client.deleteTURNKey(uid);
    log('turn_key_rolled_back');
  } catch (rollbackError) {
    // Preserve the primary provisioning error; the next deployment reconciles any remaining orphan.
    log('turn_key_rollback_failed', { reason: safeDiagnostic(rollbackError).trim() || 'delete_failed' });
  }
}

export function turnKeyPrefix(workerName) {
  return `${TURN_KEY_PREFIX}${workerName}-`;
}

export function turnKeyName(workerName, deploymentId) {
  return `${turnKeyPrefix(workerName)}${deploymentId.slice(0, TURN_KEY_ID_LENGTH)}`;
}

function hasTURNBinding(settings) {
  return settings.bindings.some(binding => binding.name === SECRET && binding.type === 'secret_text');
}

export function changedTURNBinding(before, after) {
  return Array.isArray(before.bindings) && Array.isArray(after.bindings) && hasTURNBinding(before) !== hasTURNBinding(after);
}

async function ownedKeys(client, name, optionalAccess) {
  try {
    return (await client.turnKeys()).filter(key => key.name === name);
  } catch (error) {
    // Opted-out Workers without a secret need no Realtime permission.
    if (optionalAccess && error instanceof CloudflareRequestError && error.status === 403) return [];
    throw error;
  }
}

export async function turnRepairReason(client, settings, state, enabled) {
  const bound = hasTURNBinding(settings);
  if (enabled) return bound ? null : 'turn_missing';
  if (bound) return 'turn_disabled';
  // Secret removal can succeed before key deletion. Retry cleanup without a Worker upload.
  try {
    const keys = await ownedKeys(client, turnKeyName(state.workerName, state.deploymentId), true);
    return keys.length ? 'turn_orphan' : null;
  } catch {
    // The apply phase retries and reports a sanitized warning if access still fails.
    return 'turn_cleanup_unverified';
  }
}

export async function provisionTURN({ client, workerName, deploymentId, enabled, log }) {
  const name = turnKeyName(workerName, deploymentId);
  try {
    const settings = await client.settings();
    if (!Array.isArray(settings?.bindings)) {
      const warning = 'Managed TURN provisioning was skipped because the Worker bindings could not be verified.';
      log('turn_provisioning_skipped', { reason: warning });
      return warning;
    }
    const bound = hasTURNBinding(settings);
    if (enabled && bound) {
      log('turn_provisioning_reused');
      return;
    }
    if (!enabled && bound) await client.deleteSecret(SECRET);
    const keys = await ownedKeys(client, name, !enabled && !bound);
    // The secret is write-only. Once an orphan is known, any deletion failure needs attention.
    for (const key of keys) await client.deleteTURNKey(key.uid);
    if (enabled) {
      const created = await client.createTURNKey(name);
      const createdUid = typeof created?.uid === 'string' && created.uid.trim().length > 0 ? created.uid : null;
      const ownedCreatedUid = createdUid && (created?.name === undefined || created.name === name) ? createdUid : null;
      let key;
      try {
        key = parseCreatedTURNKey(created, name);
      } catch (error) {
        if (ownedCreatedUid) await rollbackTURNKey(client, ownedCreatedUid, log);
        throw error;
      }
      try {
        await client.putSecret(SECRET, JSON.stringify({ key_id: key.uid, api_token: key.secret }));
      } catch (error) {
        // Only delete the new key when Cloudflare definitively rejected the secret binding.
        // A 5xx or transport timeout is ambiguous: deleting could break a persisted binding.
        if (isDefinitivePutSecretRejection(error)) {
          await rollbackTURNKey(client, key.uid, log);
        } else {
          log('turn_key_rollback_skipped', { reason: 'ambiguous_secret_write' });
        }
        throw error;
      }
      log('turn_provisioning_ready');
      return;
    }
  } catch (error) {
    const warning = (enabled ? PROVISION_WARNING : CLEANUP_WARNING) + safeDiagnostic(error);
    log('turn_provisioning_skipped', { reason: warning });
    return warning;
  }
  log('turn_provisioning_skipped', { reason: 'disabled' });
}
