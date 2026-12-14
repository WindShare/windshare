import { createHash } from 'node:crypto';
import { createReadStream } from 'node:fs';

// A debug archive can be several hundred MB. Keep the peak memory cost independent of image size.
export async function sha256File(path) {
  const hash = createHash('sha256');
  for await (const chunk of createReadStream(path)) hash.update(chunk);
  return hash.digest('hex');
}
