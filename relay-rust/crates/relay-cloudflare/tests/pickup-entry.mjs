import Relay, { PairingObject as Pairing } from '../entry.mjs';
import { probeShard, probeWorker } from '../../pairing-cloudflare/tests/probe.mjs';
export { AccessObject, ShareRelayObject } from '../entry.mjs';

export default probeWorker(Relay, 'self-hosted-v1');
export const PairingObject = probeShard(Pairing);
