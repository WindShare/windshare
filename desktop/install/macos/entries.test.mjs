import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import {
  MACOS_DOCUMENT_CONTENT_TYPES,
  MACOS_DOCUMENT_HANDLER_RANK,
  MACOS_DOCUMENT_TYPE_ROLE,
  MACOS_SERVICE_SELECTOR,
  MACOS_SERVICE_SEND_FILE_TYPES,
  MACOS_SERVICE_SEND_TYPES,
  appInfoPlist,
  servicesMenuStrings,
  writeMacosMeta,
} from './entries.mjs';
import { resolveMacosPackagingPlan } from './plan.mjs';

function decodeXmlEntities(value) {
  return value
    .replaceAll('&apos;', "'")
    .replaceAll('&quot;', '"')
    .replaceAll('&gt;', '>')
    .replaceAll('&lt;', '<')
    .replaceAll('&amp;', '&');
}

function parsePlistXml(xmlText) {
  const body = xmlText.match(/<plist\b[^>]*>([\s\S]*?)<\/plist>/u);
  assert.ok(body, 'Expected <plist> root element');
  const tokens = [...body[1].matchAll(/<\/?[a-zA-Z]+(?:\s*\/)?>|[^<]+/gu)]
    .map(match => match[0])
    .filter(token => token.startsWith('<') || token.trim().length > 0);
  let pos = 0;
  function readValue() {
    const tag = tokens[pos++];
    if (tag === '<true/>') return true;
    if (tag === '<false/>') return false;
    if (tag === '<dict/>') return {};
    if (tag === '<array/>') return [];
    if (tag === '<string>') {
      const text = tokens[pos] === '</string>' ? '' : decodeXmlEntities(tokens[pos++]);
      assert.equal(tokens[pos++], '</string>');
      return text;
    }
    if (tag === '<array>') {
      const items = [];
      while (pos < tokens.length && tokens[pos] !== '</array>') items.push(readValue());
      assert.equal(tokens[pos++], '</array>');
      return items;
    }
    if (tag === '<dict>') {
      const dict = {};
      while (pos < tokens.length && tokens[pos] !== '</dict>') {
        assert.equal(tokens[pos++], '<key>');
        const key = decodeXmlEntities(tokens[pos++]);
        assert.equal(tokens[pos++], '</key>');
        dict[key] = readValue();
      }
      assert.equal(tokens[pos++], '</dict>');
      return dict;
    }
    throw new Error(`Unexpected plist token: ${tag}`);
  }
  const value = readValue();
  assert.equal(pos, tokens.length, 'Unexpected trailing plist tokens');
  return value;
}

test('macOS channel identities, Info.plist, and localized strings stay isolated and valid', async () => {
  const macosIdentity = ({ channel, version }) => resolveMacosPackagingPlan({
    channel, env: { WINDSHARE_PACKAGE_VERSION: version },
  }).appIdentity;
  const dev = macosIdentity({ version: '0.1.0' });
  const rel = macosIdentity({ channel: 'release', version: 'v1.2.3' });
  assert.equal(rel.version, '1.2.3');
  assert.equal(rel.bundleVersion, '1.2.3');
  assert.notEqual(dev.bundleId, rel.bundleId);
  assert.notEqual(dev.appName, rel.appName);
  assert.notEqual(dev.bundleName, rel.bundleName);
  assert.notEqual(dev.binName, rel.binName);
  assert.equal(dev.appName, `${dev.bundleName}.app`);
  assert.equal(rel.appName, `${rel.bundleName}.app`);

  for (const invalid of [
    { channel: 'unknown' },
    { channel: 'release' },
    { version: '1.2-beta' },
  ]) {
    assert.throws(() => macosIdentity(invalid));
  }

  for (const id of [dev, rel]) {
    const parsed = parsePlistXml(appInfoPlist(id));
    assert.equal(parsed.CFBundleIdentifier, id.bundleId);
    assert.equal(parsed.CFBundleDisplayName, id.bundleName);
    assert.equal(parsed.CFBundleName, id.bundleName);
    assert.equal(parsed.CFBundleShortVersionString, id.version);
    assert.equal(parsed.CFBundleVersion, id.bundleVersion);
    assert.equal(parsed.CFBundleURLTypes, undefined);
    assert.deepEqual(parsed.CFBundleDocumentTypes, [
      {
        CFBundleTypeName: 'Files and Folders',
        CFBundleTypeRole: MACOS_DOCUMENT_TYPE_ROLE,
        LSHandlerRank: MACOS_DOCUMENT_HANDLER_RANK,
        LSItemContentTypes: [...MACOS_DOCUMENT_CONTENT_TYPES],
      },
    ]);
    assert.deepEqual(parsed.NSServices, [
      {
        NSMenuItem: { default: id.actionLabelEn },
        NSMessage: MACOS_SERVICE_SELECTOR,
        NSPortName: id.bundleName,
        NSRestricted: true,
        NSRequiredContext: {},
        NSSendFileTypes: [...MACOS_SERVICE_SEND_FILE_TYPES],
        NSSendTypes: [...MACOS_SERVICE_SEND_TYPES],
      },
    ]);
  }

  assert.equal(
    servicesMenuStrings(rel, 'zh-Hans'),
    '"Share with WindShare" = "用 WindShare 分享";\n',
  );
  assert.equal(
    servicesMenuStrings(dev, 'zh-Hans'),
    '"Share with WindShare (Dev)" = "用 WindShare 分享 (Dev)";\n',
  );
  const appPlist = appInfoPlist(rel);
  const parsedRelPlist = parsePlistXml(appPlist);

  const root = await mkdtemp(join(tmpdir(), 'windshare-macos-meta-'));
  try {
    await writeMacosMeta(root, dev);
    const meta = await readFile(join(root, 'install.meta'), 'utf8');
    assert.deepEqual(meta.trimEnd().split('\n'), [
      dev.channel, dev.version, dev.bundleId, dev.appName, dev.binName, 'archive',
    ]);
    if (process.platform === 'darwin') {
      const appPlistPath = join(root, 'App-Info.plist');
      const stringsPath = join(root, 'ServicesMenu.strings');
      await writeFile(appPlistPath, appPlist);
      await writeFile(stringsPath, servicesMenuStrings(rel, 'zh-Hans'));
      for (const file of [appPlistPath, stringsPath]) {
        const lint = spawnSync('plutil', ['-lint', '-s', file], { encoding: 'utf8' });
        assert.equal(lint.status, 0, lint.stderr || lint.stdout);
      }
      const converted = spawnSync('plutil', ['-convert', 'json', '-o', '-', appPlistPath], { encoding: 'utf8' });
      assert.equal(converted.status, 0, converted.stderr || converted.stdout);
      assert.deepEqual(JSON.parse(converted.stdout), parsedRelPlist);
    }
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});
