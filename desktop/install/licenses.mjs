import { chmod, copyFile, mkdir } from 'node:fs/promises';
import { dirname, join } from 'node:path';

const repository = new URL('../../', import.meta.url);

// Keep package-relative paths portable so the archive installer can use the
// same inventory for ownership checks without trusting a directory listing.
const sources = {
  NOTICE: 'NOTICE',
  LICENSE: 'LICENSE',
  'THIRD_PARTY_LICENSES/pion-sctp-LICENSE': 'third_party/pion/sctp/LICENSE',
  'THIRD_PARTY_LICENSES/manrope-OFL.txt': 'desktop/crates/windshare-ui/assets/fonts/OFL.txt',
};

export const LICENSE_FILES = Object.freeze(Object.keys(sources));

export async function stageLicenses(directory) {
  for (const name of LICENSE_FILES) {
    const target = join(directory, name);
    await mkdir(dirname(target), { recursive: true });
    await copyFile(new URL(sources[name], repository), target);
    await chmod(target, 0o644);
  }
}
