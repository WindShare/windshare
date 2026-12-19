import { describe, expect, expectTypeOf, it } from 'vitest'
import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  MIN_PUBLIC_USD_MINOR,
  defaultDonationConfig,
  type WallSubmission,
} from '../src/model'
import { sanitizeAndTruncatePlainText } from '../src/sanitize'
import { preparePublicSubmission } from '../src/wall/review'
import { determineInitialVisibility } from '../src/wall/visibility'
import { toAfdianCommitInput } from '../src/webhooks/handlers'
import { createInMemoryWallStoreWithDb, createWallStoreFromDb } from './wall-harness'

const publicDonation = {
  amountMinor: MIN_PUBLIC_USD_MINOR,
  currency: 'USD',
  config: defaultDonationConfig(),
}

function classify(displayName: string | null, message: string | null) {
  return determineInitialVisibility({
    ...publicDonation,
    submission: preparePublicSubmission(displayName, message),
  })
}

describe('public wall text', () => {
  it('keeps the reviewed text and decision together through submission', () => {
    const email = 'alice@example.org'
    const prepared = preparePublicSubmission('Alice', 'Thanks')
    const unchecked = { kind: 'public', displayName: null, message: email, reviewReason: null } as const
    expectTypeOf(unchecked).not.toExtend<WallSubmission>()
    expectTypeOf({ ...prepared, message: email }).not.toExtend<WallSubmission>()
    expectTypeOf({ ...prepared, reviewReason: null }).not.toExtend<WallSubmission>()
    expectTypeOf({ kind: 'private', displayName: 'Alice' } as const).not.toExtend<WallSubmission>()
    expectTypeOf({ kind: 'private', message: email } as const).not.toExtend<WallSubmission>()
    expectTypeOf({ kind: 'private', reviewReason: null } as const).not.toExtend<WallSubmission>()

    expect(Reflect.set(prepared, 'message', email)).toBe(false)
    expect(preparePublicSubmission('Alice', email).reviewReason).toBe('pii_detected')
  })

  it('distinguishes identical visible text with different contact evidence before clipping', () => {
    const prefix = '1381234567'.padStart(MAX_MESSAGE_CODEPOINTS, '谢')
    const clipped = preparePublicSubmission(null, prefix + '8')
    const exact = preparePublicSubmission(null, prefix)
    expect(clipped.message).toBe(exact.message)
    expect(clipped.reviewReason).toBe('pii_detected')
    expect(exact.reviewReason).toBeNull()
  })

  it('sends common bare domains to review in either field without requiring a URL scheme', () => {
    for (const text of [
      'example.com/ad', '支持：Donate.Example.CN！', '（ＥＸＡＭＰＬＥ．ＯＲＧ）',
      'example.com', 'example.CN', 'promo.example.net', 'Node.js 和 example.com',
      't.me/channel', 'bit.ly/a', 't.me', '…example.com/ad',
    ]) {
      const pending = { kind: 'pending_review', reason: 'url_detected' }
      expect(classify(text, null)).toEqual(pending)
      expect(classify(null, text)).toEqual(pending)
    }
  })

  it('keeps technical terms, dotted names and versions on the automatic publication path', () => {
    for (const text of ['Node.js / Vue.js', 'John.Doe', 'WindShare v1.0', '感谢支持 .NET', 'README.md', 'v1.0.0-beta']) {
      expect(classify(text, '谢谢！')).toEqual({ kind: 'published' })
    }
  })

  it('treats slashes in technology lists like spaced separators in either field', () => {
    for (const text of [
      'ASP.NET/C#', 'ASP.NET / C#', 'ASP.NET/ C#', 'ASP.NET /C#', 'ＡＳＰ．ＮＥＴ／Ｃ＃',
      'ASP.NET/React', 'asp.net/react', 'Socket.IO/React', 'Socket.IO/Svelte.js',
      'VB.NET/C++', 'ML.NET', 'JSON.NET', '感谢 ASP.NET/C# 团队！',
      'System.IO/C#', 'System.IO/ C#', 'ASP.NET/C#7', 'ASP.NET/React/Vue', 'Socket.IO/Vue.js/Node.js',
      'System.IO/React/Vue.js', 'Akka.NET / F#', 'akka.net/f#',
    ]) {
      expect(classify(text, null), text).toEqual({ kind: 'published' })
      expect(classify(null, text), text).toEqual({ kind: 'published' })
    }
  })

  it('publishes software identifiers without requiring a dictionary of names', () => {
    for (const text of ['Akka.NET', 'akka.net', 'Ａｋｋａ．ＮＥＴ', 'UnlistedFramework.NET', '支持 NewLibrary.Net！']) {
      expect(classify(text, null), text).toEqual({ kind: 'published' })
      expect(classify(null, text), text).toEqual({ kind: 'published' })
    }
  })

  it('publishes technology lists regardless of term position or separator spacing', () => {
    for (const name of ['System.IO', 'ASP.NET', 'Writer.app', 'Alice.Dev', 'Artist.me']) {
      for (const slash of ['/', ' / ', '/ ', ' /', '／']) {
        for (const terms of [['React'], ['React', 'C#12'], ['React', 'F#8'], ['C#12', 'React', 'F#8']]) {
          const text = [name, ...terms].join(slash)
          expect(classify(text, null), text).toEqual({ kind: 'published' })
          expect(classify(null, text), text).toEqual({ kind: 'published' })
        }
      }
    }
  })

  it.each([
    'ASP.NET/C#12+React',
    'ASP.NET/React+C#12',
    'ASP.NET / C#12 + React',
    'System.IO/React+F#8/C#12',
    'WindShare.app？C#12写的？',
  ])('publishes language versions in mixed lists and questions: %s', text => {
    expect(classify(text, null)).toEqual({ kind: 'published' })
    expect(classify(null, text)).toEqual({ kind: 'published' })
  })

  it('allows questions after software names and lists without treating the next word as a query', () => {
    for (const text of [
      'WindShare.app？Mac 也能用吗', 'WindShare.app?Mac 也能用吗', 'System.IO/React？Windows 支持吗',
      'WindShare.app？Mac&Windows 都能用吗', 'ＡＳＰ．ＮＥＴ／Ｒｅａｃｔ／Ｃ＃１２？Mac 呢',
    ]) {
      expect(classify(text, null), text).toEqual({ kind: 'published' })
      expect(classify(null, text), text).toEqual({ kind: 'published' })
    }
  })

  it('keeps URL and contact evidence in either field alongside versioned languages and questions', () => {
    for (const text of [
      'https://asp.net/React/C#12', 'WindShare.app？ref=wall', 'example.net/api#12',
      'example.app?hello%20world', 'example.app?flag&ref=wall',
      'ASP.NET/React/C#12?ref=wall', 'ASP.NET/C#12/chat#invite', 'ASP.NET/C#12/report.pdf',
      'ASP.NET/React/C#12 example.org', 'ASP.NET/React/F#8 t.me/group',
      'ASP.NET/C#12+React example.org', 'ASP.NET/React+C#12?ref=wall',
      'ASP.NET/C#12+React#invite', 'System.IO/React+F#8/report.pdf', 'example.net/React+C#invite',
    ]) {
      const pending = { kind: 'pending_review', reason: 'url_detected' }
      expect(classify(text, null), text).toEqual(pending)
      expect(classify(null, text), text).toEqual(pending)
    }
    for (const text of [
      'ASP.NET/React/C#12 a@b.org', 'WindShare.app？Mac 13812345678',
      'ASP.NET/C#12+React a@b.org', 'WindShare.app？C#12写的？ 13812345678',
    ]) {
      const pending = { kind: 'pending_review', reason: 'pii_detected' }
      expect(classify(text, null), text).toEqual(pending)
      expect(classify(null, text), text).toEqual(pending)
    }
  })

  it('still reviews independent links, URL details and contacts alongside technology names', () => {
    for (const text of [
      'https://asp.net/C#', 'www.socket.io/React', 'ASP.NET/C# 和 example.org',
      'Socket.IO/React t.me/channel', 'asp.net/React?ref=wall', 'socket.io/chat#invite',
      'example.com/C#', 'promo.asp.net', 'ASP.NET:8080', 'example.me#-deal',
      'asp.net/assets/index.html', 'socket.io/v4/client-api', 'paint.net/download',
      'https://Akka.NET', 'System.IO/React?ref=wall', 'docs.akka.net', 'System.IO/React，访问 example.com',
      'Akka.NET t.me/channel', 'System.IO/assets/main.js', 'Akka.NET/bundle.js',
      'example.io/report.pdf', 'example.dev/theme/app.css', 'example.net/bundle.min.js',
    ]) {
      expect(classify(null, text), text).toEqual({ kind: 'pending_review', reason: 'url_detected' })
    }
    const contact = { kind: 'pending_review', reason: 'pii_detected' }
    expect(classify('ASP.NET/C#', 'alice@example.org')).toEqual(contact)
    expect(classify(null, 'ASP.NET/C# 13812345678')).toEqual(contact)
    const prefix = 'ASP.NET/C#'.padEnd(MAX_MESSAGE_CODEPOINTS - 5, '谢')
    expect(classify(null, prefix + 'bob@example.org')).toEqual(contact)
    expect(classify('Akka.NET', 'System.IO/React bob@example.net')).toEqual(contact)
    const namePrefix = 'System.IO/React'.padEnd(MAX_DISPLAY_NAME_CODEPOINTS - 5, '谢')
    expect(classify(namePrefix + '13812345678', 'Akka.NET')).toEqual(contact)
  })

  it('preserves phone boundaries before compatibility normalization and detects full-width contacts', () => {
    for (const text of [
      '联系电话①138 1234 5678', '手机：＋８６13812345678', '13812345678②',
      '①138\u200D12345678', '①１３８１２３４５６７８', '＋８６１３８１２３４５６７８',
      'ａｌｉｃｅ＠ｅｘａｍｐｌｅ．ｃｏｍ', 'alice＠example.com', 'alice@ma\u200Dil.example.com',
    ]) {
      const pending = { kind: 'pending_review', reason: 'pii_detected' }
      expect(classify(text, null), text).toEqual(pending)
      expect(classify(null, text), text).toEqual(pending)
    }
    expect(classify(null, '订单号 20261121138123456789')).toEqual({ kind: 'published' })
  })

  it('reviews contact separators in either field without rewriting the displayed text', () => {
    for (const text of [
      '138  1234  5678', '138\u00A0\u00A01234\u3000 5678', '+86  138 ‑ 1234 – 5678',
      '138‐1234‑5678', '138–1234—5678', '１３８−１２３４−５６７８',
      '138.1234.5678', '+86 138.1234.5678', '１３８．１２３４．５６７８', '138 . 1234 . 5678',
      'alice@example。com', 'bob@mail。example.cn', 'alice＠163。com',
      'alice @example.com', 'alice@ example.com', 'alice @ example.net', 'alice @example. com',
      'alice@example .com', 'alice @ 163 。 com', 'alice＠mail . example.com', 'a+b @ example . org',
      'Alice @Example. Com!', 'contact @example. net thanks', 'alice @example. uk!', 'alice @example. uk thank you',
    ]) {
      expect(preparePublicSubmission(text, null), text).toMatchObject({ displayName: text, reviewReason: 'pii_detected' })
      expect(preparePublicSubmission(null, text), text).toMatchObject({ message: text, reviewReason: 'pii_detected' })
    }
  })

  it('reviews line breaks around email separators after normal display cleanup', () => {
    const raw = 'alice\n@\nexample.\r\ncom'
    const visible = 'alice @ example. com'
    expect(preparePublicSubmission(raw, null)).toMatchObject({ displayName: visible, reviewReason: 'pii_detected' })
    expect(preparePublicSubmission(null, raw)).toMatchObject({ message: visible, reviewReason: 'pii_detected' })
  })

  it('keeps a sentence following a mention separate from an email domain', () => {
    for (const text of ['Thanks @Alice. Great work!', 'Thanks @WindShare. Love it!', 'thanks @bob. well done!']) {
      expect(classify(null, text), text).toEqual({ kind: 'published' })
      expect(classify(text, null), text).toEqual({ kind: 'published' })
    }
    expect(classify(null, 'Thanks @Alice. Great work! bob @ example . com'))
      .toEqual({ kind: 'pending_review', reason: 'pii_detected' })
  })

  it('keeps phone grouping and email punctuation local to the contact', () => {
    for (const text of [
      '谢谢 WindShare。CN 用户也很流畅！', '订单号 9138  1234  5678', '订单号 138‑1234‑56789',
      '编号 13  81234  5678', '编号 138  1234  567',
      '订单号 9138.1234.5678', '订单号 138.1234.56789', '13.81234.5678', '138.1234.567', '2026.12.19',
    ]) {
      expect(classify(null, text), text).toEqual({ kind: 'published' })
    }
    for (const text of [
      'alice@example.com。t.me/group', 'alice@example。com。https://example.test',
      'alice @ example . com。t.me/group', 'alice @ example.com. https://example.test',
      'Thanks @Alice. t.me', 'Thanks @Alice. example.org', 'Thanks @Alice. https://example.test',
      'Thanks @Alice. t.me/group', '138.1234.5678 example.org',
    ]) {
      expect(classify(null, text), text).toEqual({ kind: 'pending_review', reason: 'url_detected' })
    }
  })

  it('keeps explicit links recognizable after punctuation without reclassifying email domains', () => {
    for (const text of [
      '去看…www.example.com', '...www.example.test', '-www.example.org',
      '看这儿…t.me/channel', '-discord.gg/test', '...telegram.me/group', '-wa.me/123',
      '…bit.ly/a', '-tinyurl.com/x', '…ｗｗｗ．ｅｘａｍｐｌｅ．ｃｏｍ',
      'alice@mail.example.com …t.me/group',
    ]) {
      expect(classify(null, text), text).toEqual({ kind: 'pending_review', reason: 'url_detected' })
    }
    expect(classify(null, 'alice@mail.www.example.com')).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
  })

  it('requires more than an ambiguous suffix for names, technical terms and application bundles', () => {
    for (const text of [
      'WindShare.app 很好用！', '喜欢 ASP.NET Core', 'VB.NET', 'System.IO', '感谢 Socket.IO',
      '喜欢 asp.net core', 'Vb.Net', 'ADO.NET', 'System.Net', 'Socket.IO/Node.js', 'socket.io/vue.js',
      'Node.js/React', 'Vue.js/Vite', 'Socket.IO/Node.js.',
      'WindShare.app/Contents/MacOS', '/Applications/WindShare.app/Contents/MacOS/WindShare',
      'Alice.Dev', 'Alice.Me', 'alice.dev', 'windshare.app', '如何打开 WindShare.app？谢谢', 'ASP.Net',
      'Example.NET', 'EXAMPLE.NET', 'example.net', 'example.NET', 'ASP.NET/C# 和 example.net',
    ]) {
      expect(classify(text, '支持！'), text).toEqual({ kind: 'published' })
      expect(classify(null, text), text).toEqual({ kind: 'published' })
    }
    for (const text of [
      'example.app/download', 'Alice.Dev?ref=test', 'example.io:8080', 'alice.me#info',
      'ASP.NET/docs', 'www.windshare.app', 'https://alice.dev', 'promo.example.dev',
      'www.Example.NET', 'EXAMPLE.NET:8080', 'example.net?ref=wall', 'example.io/script.js', 'socket.io/docs',
      'https://WindShare.app/Contents/MacOS', 'asp.net core 和 example.com',
    ]) {
      expect(classify(null, text), text).toEqual({ kind: 'pending_review', reason: 'url_detected' })
    }
  })

  it('checks the normalized name and message independently, preserving review reason priority', () => {
    for (const mark of ['\u034F', '\u2061', '\u2062', '\u2063', '\u2064', '\u200D', '\uFE0F']) {
      const pendingUrl = { kind: 'pending_review', reason: 'url_detected' }
      const pendingContact = { kind: 'pending_review', reason: 'pii_detected' }
      expect(classify(null, 'https:' + mark + '//docs.example')).toEqual(pendingUrl)
      expect(classify('example.c' + mark + 'om', null)).toEqual(pendingUrl)
      expect(classify('alice' + mark + '@mail.example.com', null)).toEqual(pendingContact)
      expect(classify(null, '１３８' + mark + '１２３４５６７８')).toEqual(pendingContact)
    }
    expect(classify('alice@www.example.com', null)).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
    expect(classify('alice@mail.example.com', 'example.org')).toEqual({ kind: 'pending_review', reason: 'url_detected' })
    expect(classify('alice', '@mail.example')).toEqual({ kind: 'published' })
  })

  it('preserves join controls and presentation selectors in visible text and drops empty display values', () => {
    const text = 'Ａｌｉｃｅ 👩‍💻 ❤️ می\u200Cخواهم'
    expect(sanitizeAndTruncatePlainText(text, MAX_MESSAGE_CODEPOINTS)).toBe(text)
    expect(sanitizeAndTruncatePlainText('\u034F \u2064\uFE0F\u200D', MAX_DISPLAY_NAME_CODEPOINTS)).toBeNull()
    expect(sanitizeAndTruncatePlainText('\u034FA', 1)).toBeNull()
  })

  it('keeps complete graphemes that exactly fill the code point budget, even with more text after them', () => {
    const displayName = '😀'.repeat(MAX_DISPLAY_NAME_CODEPOINTS - 3) + '👩‍💻'
    const message = '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 1) + '😀'
    for (const tail of ['', '更多']) {
      expect(preparePublicSubmission(displayName + tail, message + tail)).toMatchObject({ displayName, message })
    }
  })

  it('discards the entire grapheme crossing a public field limit', () => {
    const name = '😀'.repeat(MAX_DISPLAY_NAME_CODEPOINTS - 1)
    for (const cluster of ['👩‍💻', '👍🏽', '🇨🇳', '❤️', 'e\u0301']) {
      expect(preparePublicSubmission(name + cluster, null).displayName, cluster).toBe(name)
    }
    const note = '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 2)
    expect(preparePublicSubmission(null, note + '👩‍💻').message).toBe(note)
    const oversized = 'a' + '\u0301'.repeat(MAX_DISPLAY_NAME_CODEPOINTS)
    expect(preparePublicSubmission(oversized, null).displayName).toBeNull()
  })

  it('keeps trimming at grapheme boundaries and drops invisible prefixes', () => {
    const name = '赞'.repeat(MAX_DISPLAY_NAME_CODEPOINTS - 3)
    expect(preparePublicSubmission(name + ' \u0600 x', null).displayName).toBe(name)
    const invisible = '\u034F'.repeat(MAX_DISPLAY_NAME_CODEPOINTS)
    expect(preparePublicSubmission(invisible + 'A', null).displayName).toBeNull()
  })

  it('reviews contacts only if part of them survives grapheme truncation', () => {
    const prefix = '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 2)
    for (const [contact, shown] of [['13\u200D812345678', '1'], ['ba\u200D@example.org', 'b']] as const) {
      expect(preparePublicSubmission(null, prefix + contact)).toMatchObject({
        message: prefix + shown, reviewReason: 'pii_detected',
      })
    }
    const visible = prefix + '谢'
    for (const contact of ['1\u200D3812345678', 'a\u200D@example.org']) {
      expect(preparePublicSubmission(null, visible + contact)).toMatchObject({
        message: visible, reviewReason: null,
      })
    }
  })

  it('retains review evidence when a paid order cuts through a phone number or email', () => {
    const { store } = createInMemoryWallStoreWithDb()
    const before = store.getPublicWallSnapshot()
    const now = 1_760_000_000
    const samples = [
      { prefix: '👩‍💻' + '谢'.repeat(127), contact: '13812345678', shown: '1381234567' },
      { prefix: '👨‍👩‍👧‍👦' + '谢'.repeat(122), contact: 'bob@example.cn', shown: 'bob@example' },
      { prefix: '…' + '谢'.repeat(129), contact: '１３８１２３４５６７８', shown: '１３８１２３４５６７' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 12), contact: '138  1234  5678', shown: '138  1234  5' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 11), contact: '138‑1234‑5678', shown: '138‑1234‑56' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 13), contact: 'alice@example。com', shown: 'alice@example' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 11), contact: '138.1234.5678', shown: '138.1234.56' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 15), contact: 'alice\n@ example . com', shown: 'alice @ example' },
    ]
    for (const [index, { prefix, contact, shown }] of samples.entries()) {
      const input = toAfdianCommitInput({
        outTradeNo: String(index), userId: 'donor', status: 2, totalAmount: '10.00',
        remark: prefix + contact, donatedAt: now,
      }, { amountMinor: 1000, currency: 'CNY', minorDigits: 2, knownCurrency: true }, 'Alice')
      expect(input.submission).toEqual({
        kind: 'public', displayName: 'Alice', message: prefix + shown, reviewReason: 'pii_detected',
      })
      const { record } = store.commitDonation(input, now)
      expect(record.visibility).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
      expect(record.message).toBe(prefix + shown)
    }
    expect(store.getPublicWallSnapshot()).toEqual(before)
  })

  it('checks clipped names but does not hold messages for wholly discarded content', () => {
    const prefix = '赞'.repeat(MAX_DISPLAY_NAME_CODEPOINTS - 3)
    for (const contact of ['138.1234.5678', 'alice @ example . net', 'alice @mail. example.com']) {
      expect(classify(prefix + contact, '谢谢')).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
    }
    const name = '👩‍💻' + '赞'.repeat(19) + '13812345678'
    expect(classify(name, '谢谢')).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
    expect(classify(name, 'example.com')).toEqual({ kind: 'pending_review', reason: 'url_detected' })
    const visible = '谢'.repeat(MAX_MESSAGE_CODEPOINTS)
    for (const tail of [
      '13812345678', '138  1234‑5678', '138.1234.5678', 'bob@example.cn', 'bob@example。cn',
      'bob @ example . cn', 'https://example.com', '谢谢',
    ]) {
      expect(preparePublicSubmission(null, visible + tail)).toMatchObject({ message: visible, reviewReason: null })
    }
  })

  it('keeps automatic checks active with either manual review setting across storage restarts', () => {
    const { store, db } = createInMemoryWallStoreWithDb()
    expect(store.getConfig()).toEqual(defaultDonationConfig())
    store.patchConfig({ requireManualReview: true })
    const restarted = createWallStoreFromDb(db)
    const config = restarted.getConfig()
    expect(config.requireManualReview).toBe(true)
    const input = { ...publicDonation, config, submission: preparePublicSubmission('李明', 'Thank you!') }
    expect(determineInitialVisibility(input)).toEqual({ kind: 'pending_review', reason: 'moderation_mode' })
    expect(determineInitialVisibility({ ...input, submission: preparePublicSubmission('李明', 'example.com') }))
      .toEqual({ kind: 'pending_review', reason: 'url_detected' })
  })
})
