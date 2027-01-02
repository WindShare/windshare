import Worker, { PairingKernel } from './build/index.js';
import { pairingObject } from '../pairing-cloudflare/object.mjs';

export const PairingObject = pairingObject(PairingKernel.official);
export default Worker;
