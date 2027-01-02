import { generateKeyPairSync, sign } from 'node:crypto';

const publicBytes = key => Buffer.from(key.export({ format: 'jwk' }).x, 'base64url');
const uint32 = value => {
  const bytes = Buffer.alloc(5);
  bytes[0] = 0x1a;
  bytes.writeUInt32BE(value, 1);
  return bytes;
};

function signed(key, domain, parts) {
  const payload = Buffer.concat(parts);
  const preimage = Buffer.concat([Buffer.from('windshare/' + domain + '/v1\0'), payload]);
  return Buffer.concat([payload, sign(null, preimage, key)]).toString('base64url');
}

// Keep private keys inside this test. Only the root public key reaches the
// Worker, including when exercising same-generation key replacement.
export function authority() {
  const root = generateKeyPairSync('ed25519');
  const issuer = publicBytes(root.publicKey);
  const now = Math.floor(Date.now() / 1000);
  return {
    root: issuer.toString('base64url'),
    issue(number, { account = 1, until = now + 3600, domain = 'pairing-ticket' } = {}) {
      const key = generateKeyPairSync('ed25519');
      const cert = signed(root.privateKey, 'authority-certificate', [
        Buffer.from([0x86, 1, 0x58, 32]), issuer, Buffer.from([number, 0x58, 32]),
        publicBytes(key.publicKey), uint32(now - 120), uint32(now + 7200),
      ]);
      const ticket = signed(key.privateKey, domain, [
        Buffer.from([0x88, 1, 0x58, 32]), issuer, Buffer.from([number, 0x50]),
        Buffer.alloc(16, account), Buffer.from([0x50]), Buffer.alloc(16, 2),
        uint32(now - 60), uint32(until), Buffer.from('\x67pairing'),
      ]);
      return { Authorization: 'Bearer ' + ticket + '.' + cert };
    },
  };
}
