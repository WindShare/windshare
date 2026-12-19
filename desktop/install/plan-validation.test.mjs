import assert from 'node:assert/strict';
import test from 'node:test';
import {
  parseCanonicalReleaseVersion,
  resolvePackagingReleaseContext,
} from './plan-validation.mjs';

test('parseCanonicalReleaseVersion trims valid vX.Y.Z tags and rejects non-canonical inputs', () => {
  assert.deepEqual(parseCanonicalReleaseVersion(' v0.4.12\n'), {
    tag: 'v0.4.12',
    version: '0.4.12',
    components: [0, 4, 12],
  });
  for (const [input, pattern] of [
    [123, /must be a string/u],
    [null, /must be a string/u],
    ['', /expected canonical vX\.Y\.Z/u],
    ['0.4.12', /expected canonical vX\.Y\.Z/u],
    ['v01.4.12', /expected canonical vX\.Y\.Z/u],
    ['v1.2.3.4', /expected canonical vX\.Y\.Z/u],
    ['v1.2.3-rc1', /expected canonical vX\.Y\.Z/u],
  ]) {
    assert.throws(() => parseCanonicalReleaseVersion(input), pattern, `input: ${JSON.stringify(input)}`);
  }
});

test('resolvePackagingReleaseContext enforces channel, profile, and stamped release invariants', () => {
  assert.deepEqual(resolvePackagingReleaseContext({ platformLabel: 'Linux' }), {
    channel: 'development',
    profile: 'release',
    release: null,
  });
  assert.deepEqual(
    resolvePackagingReleaseContext({
      platformLabel: 'Windows',
      channel: 'release',
      profile: 'release',
      releaseVersion: '  v1.2.3  ',
    }),
    {
      channel: 'release',
      profile: 'release',
      release: { tag: 'v1.2.3', version: '1.2.3', components: [1, 2, 3] },
    },
  );
  assert.deepEqual(
    resolvePackagingReleaseContext({
      platformLabel: 'Linux',
      channel: 'development',
      profile: 'debug',
      releaseVersion: '   ',
    }),
    {
      channel: 'development',
      profile: 'debug',
      release: null,
    },
  );

  for (const [input, pattern] of [
    [{ channel: 'staging' }, /Unknown installation channel/u],
    [{ profile: 'opt' }, /Unsupported desktop profile/u],
    [{ channel: 'release', profile: 'release', releaseVersion: 42 }, /must be a string/u],
    [{ channel: 'development', profile: 'release', releaseVersion: 'v1.0.0' }, /WINDSHARE_INSTALL_CHANNEL="release"/u],
    [{ platformLabel: 'Linux', channel: 'release', profile: 'debug', releaseVersion: 'v1.0.0' }, /Stamped Linux release packaging requires the "release" profile/u],
    [{ platformLabel: 'Windows', channel: 'release', profile: 'debug', releaseVersion: 'v1.0.0' }, /Stamped Windows release packaging requires the "release" profile/u],
    [{ channel: 'release', profile: 'release', releaseVersion: '1.0.0' }, /expected canonical vX\.Y\.Z/u],
  ]) {
    assert.throws(() => resolvePackagingReleaseContext(input), pattern, `input: ${JSON.stringify(input)}`);
  }
});
