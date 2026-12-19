import { join } from 'node:path';

export function resolveSigning(thumbprint, timestampUrl, releaseVersion) {
  const url = timestampUrl?.trim() || null;
  if (!thumbprint) {
    if (url) throw new Error('WINDSHARE_SIGNING_TIMESTAMP_URL requires WINDSHARE_SIGNING_THUMBPRINT');
    return null;
  }
  if (!/^[\da-f]{40}$/iu.test(thumbprint)) {
    throw new Error('WINDSHARE_SIGNING_THUMBPRINT must be a 40-digit hexadecimal certificate thumbprint');
  }
  // A channel selects the installed identity. Only a tagged release promises
  // that the published bytes can still be verified after certificate expiry.
  if (releaseVersion && !url) {
    throw new Error('Signed Windows releases require WINDSHARE_SIGNING_TIMESTAMP_URL');
  }
  if (url) {
    const server = URL.parse(url);
    if (!server || !/^https?:\/\//iu.test(url) || /[\s"\\#\p{Cc}]/u.test(url) || server.username || server.password) {
      throw new Error('WINDSHARE_SIGNING_TIMESTAMP_URL must be an HTTP(S) URL without credentials or fragments');
    }
  }
  return { thumbprint, timestampUrl: url };
}

export function signingCommand(sdk, { thumbprint, timestampUrl }) {
  return [
    join(sdk.directory, 'signtool.exe'), 'sign', '/fd', 'SHA256', '/sha1', thumbprint, '/s', 'My',
    ...(timestampUrl ? ['/tr', timestampUrl, '/td', 'SHA256'] : []),
  ];
}

export function innoSignTool(sdk, signing) {
  if (!signing) return null;
  // ISCC expands $f, $p and $q even inside quoted arguments. Only the final
  // filename placeholder is allowed to come from the compiler.
  const quote = value => '$q' + value.replaceAll('$', () => '$$') + '$q';
  const command = signingCommand(sdk, signing).map(quote).join(' ');
  const name = 'windshare';
  return { name, option: '/S' + name + '=' + command + ' $f' };
}
