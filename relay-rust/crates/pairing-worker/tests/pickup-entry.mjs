import Worker, { PairingObject as Pairing } from '../entry.mjs';
import { probeShard, probeWorker } from '../../pairing-cloudflare/tests/probe.mjs';

export default probeWorker(Worker, 'official-v1');
export const PairingObject = probeShard(Pairing);
