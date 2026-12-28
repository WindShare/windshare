import { appendFile } from 'node:fs/promises';
import { pathToFileURL } from 'node:url';
import { writeGithubOutputs } from './reporting.mjs';

const QUEUE_TIMEOUT_MS = 10_000;
const GROUP = 'cloudflare-relay';

export async function replacementRun(env, fetchImpl = fetch) {
  if (env.GITHUB_EVENT_NAME !== 'push') return null;
  // The queue contains only eligible deployments. Comparing against branch HEAD
  // would discard source updates followed by a docs-only push with no replacement.
  const url = `${env.GITHUB_API_URL}/repos/${env.GITHUB_REPOSITORY}/actions/concurrency_groups/${GROUP}`;
  const response = await fetchImpl(url, {
    headers: { Authorization: `Bearer ${env.GH_TOKEN}`, 'X-GitHub-Api-Version': '2026-03-10' },
    redirect: 'error', signal: AbortSignal.timeout(QUEUE_TIMEOUT_MS),
  });
  if (!response.ok) throw new Error(`Queue lookup returned HTTP ${response.status}.`);
  const { group_members: members } = await response.json();
  const current = Number(env.GITHUB_RUN_ID);
  if (!members.some(member => member.run_id === current && member.status === 'in_progress')) return null;
  return members.find(member => !member.job_id && member.status === 'pending' && member.run_id > current)?.run_id ?? null;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const operationId = process.env.GITHUB_RUN_ID;
  const replacement = await replacementRun(process.env).catch(error => {
    // Queue inspection is an optimization. GitHub still holds the deployment lock.
    console.warn(JSON.stringify({ event: 'deployment_queue_unavailable', operationId, reason: error.message }));
    return null;
  });
  if (replacement) {
    console.log(JSON.stringify({ event: 'deployment_superseded', operationId, replacement }));
    await writeGithubOutputs({ superseded: true });
    await appendFile(process.env.GITHUB_STEP_SUMMARY, `Skipped automatic deployment in favor of queued run ${replacement}.\n`);
  }
}
