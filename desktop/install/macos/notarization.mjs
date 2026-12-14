import { runTool } from './signing.mjs';

// Leave time for stapling, Gatekeeper checks and cleanup inside the release job.
const WAIT_TIMEOUT = '30m';
const NOTARY_TIMEOUT_EXIT = 124;
const SUBMISSION_ID = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/iu;

export function requireSubmissionId(value) {
  if (typeof value !== 'string' || !SUBMISSION_ID.test(value)) {
    throw new Error('Missing or invalid Apple notarization submission ID');
  }
  return value.toLowerCase();
}

export function submitDiskImage(image, notaryArgs, run = runTool) {
  let id;
  try {
    const result = run('xcrun', [
      'notarytool', 'submit', image, ...notaryArgs, '--output-format', 'json',
    ], 'submit disk image for notarization', true);
    id = requireSubmissionId(JSON.parse(result).id);
  } catch (error) {
    // A lost response does not establish whether Apple received the upload.
    console.error(JSON.stringify({ event: 'macos_notarization_submit_failed', image, code: error.code }));
    throw new Error('No confirmed Apple submission ID. Check notarytool history before resubmitting.');
  }
  console.log(JSON.stringify({ event: 'macos_notarization_submitted', image, id }));
  return id;
}

function reportRejection(id, notaryArgs, run) {
  try {
    const log = run('xcrun', ['notarytool', 'log', id, ...notaryArgs], 'download notarization log', true);
    const { statusSummary, issues } = JSON.parse(log);
    console.error(JSON.stringify({
      event: 'macos_notarization_rejected', id, statusSummary,
      issues: issues?.map(({ severity, message, path }) => ({ severity, message, path })),
    }));
  } catch (error) {
    // A diagnostic outage must never hide Apple's terminal decision.
    console.error(JSON.stringify({ event: 'macos_notarization_log_unavailable', id, code: error.code }));
  }
}

export function completeNotarization(image, id, notaryArgs, run = runTool) {
  console.log(JSON.stringify({ event: 'macos_notarization_wait', image, id, timeout: WAIT_TIMEOUT }));
  let result;
  try {
    result = JSON.parse(run('xcrun', [
      'notarytool', 'wait', id, ...notaryArgs, '--output-format', 'json', '--timeout', WAIT_TIMEOUT,
    ], `wait for notarization ${id}`, true));
  } catch (error) {
    const timeout = error.code === NOTARY_TIMEOUT_EXIT || error.code === 'ETIMEDOUT';
    const reason = timeout ? 'wait_timeout' : 'query_failed';
    console.error(JSON.stringify({ event: 'macos_notarization_interrupted', id, reason, code: error.code }));
    const detail = timeout ? `wait timed out after ${WAIT_TIMEOUT}` : 'query failed (check network and credentials)';
    throw new Error(`Notarization ${detail}. Resume submission ${id}.`);
  }
  if (requireSubmissionId(result?.id) !== id) throw new Error(`Apple returned a different submission ID for ${id}`);
  const { status } = result;
  console.log(JSON.stringify({ event: 'macos_notarization', image, id, status }));
  // notarytool can exit successfully for terminal rejections.
  if (status === 'Invalid' || status === 'Rejected') {
    reportRejection(id, notaryArgs, run);
    throw new Error(`Apple notarization rejected submission ${id} (${status}). See notarytool log ${id}.`);
  }
  if (status !== 'Accepted') throw new Error(`Unconfirmed notarization for submission ${id} (${status})`);
  run('xcrun', ['stapler', 'staple', image], `staple ticket for ${id}`);
  run('xcrun', ['stapler', 'validate', image], `validate ticket for ${id}`);
}
