// Miniflare listens on plain loopback HTTP. Recreate the console's HTTPS
// origin at the test edge so discovery and approval use the production URLs.
import RelayEntrypoint from '../entry.mjs';
export { AccessObject, ShareRelayObject } from '../entry.mjs';

export default class ConsoleEdge extends RelayEntrypoint {
  fetch(request) {
    const url = new URL(request.url);
    if (url.host === new URL(this.env.CONSOLE_ORIGIN).host) {
      url.protocol = 'https:';
      return super.fetch(new Request(url, request));
    }
    return super.fetch(request);
  }
}
