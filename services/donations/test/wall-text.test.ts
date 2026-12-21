import { describe, expect, expectTypeOf, it } from 'vitest'
import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  MIN_PUBLIC_USD_MINOR,
  defaultDonationConfig,
  type PublicWallResponse,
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

function expectWallCut(shown: string, hidden: string, reviewReason: 'pii_detected' | null) {
  const cut = shown + '│' + hidden
  const note = shown.padStart(MAX_MESSAGE_CODEPOINTS, '谢')
  expect(preparePublicSubmission(null, note + hidden), cut).toMatchObject({ message: note.trimEnd(), reviewReason })
  if (shown.length > MAX_DISPLAY_NAME_CODEPOINTS) return
  const name = shown.padStart(MAX_DISPLAY_NAME_CODEPOINTS, '谢')
  expect(preparePublicSubmission(name + hidden, null), cut).toMatchObject({ displayName: name.trimEnd(), reviewReason })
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

  it('publishes ambiguous names and paths without inferring intent from software conventions', () => {
    for (const text of [
      'Node.js / Vue.js', 'John.Doe', 'WindShare v1.0', 'README.md', 'Alice.Dev', 'Artist.me',
      'ASP.NET/C#12', 'ASP.NET/React+C#12', 'Socket.IO/Node.js', 'WindShare.app？Mac 也能用吗',
      'Node.js/logo.png', '/Apps/WindShare.app/icon.png', 'example.net/qr.png.txt',
      'example.net/login#invited', 'example.net/post#intro', 'Alice.Dev #invite',
      '/Applications/WindShare.app/Contents/MacOS', 'example.net', 'example.app/download',
      'example.net/api#12', 'example.dev/theme/app.css', 'example.io/report.pdfx',
      'example.net/docs/Node.js', 'Socket.IO/HTML', 'example.dev/index.htmlx',
    ]) {
      expect(classify(text, null), text).toEqual({ kind: 'published' })
      expect(classify(null, text), text).toEqual({ kind: 'published' })
    }
  })

  it('reviews clear link signals and separate contacts even alongside technical terms', () => {
    for (const text of [
      'https://example.app/download', 'www.socket.io/React', 'https://asp.net/React/C#12',
      'promo.example.dev', 'example.io:8080', 'Alice.Dev?ref=test', 'Ａｌｉｃｅ．Ｄｅｖ？ref=wall',
      'example.io/report.pdf', 'example.net/install.zip', 'Alice.Dev/files/Win.ZIP#v2',
      'example.io/index.html', 'example.dev/invite.html', 'example.app/page.HTM#news',
      'example.net/qr.png', 'example.io/pic.JPG', 'example.app/a/logo.svg', 'example.dev/home.php',
      '扫码：ｅｘａｍｐｌｅ．ｎｅｔ／ｑｒ．ｐｎｇ。', 'example.me/promo.webp?v2',
      'example.net/login#invite', 'example.io#INVITE', 'example.dev/chat#invite/code',
      '下载 example.app/bin/tool.dmg。', 'example.me/更新/说明.pdf', 'example.ai/install.zip',
      'ASP.NET/React+C#12?ref=wall', 'ASP.NET/C# 和 example.com', 'Socket.IO/React t.me/channel',
    ]) {
      const pending = { kind: 'pending_review', reason: 'url_detected' }
      expect(classify(text, null), text).toEqual(pending)
      expect(classify(null, text), text).toEqual(pending)
    }
    const contact = { kind: 'pending_review', reason: 'pii_detected' }
    expect(classify('ASP.NET/C#', 'alice@example.org')).toEqual(contact)
    expect(classify(null, 'ASP.NET/C# 13812345678')).toEqual(contact)
    const prefix = 'ASP.NET/C#'.padEnd(MAX_MESSAGE_CODEPOINTS - 5, '谢')
    expect(classify(null, prefix + 'bob@example.org')).toEqual(contact)
  })

  it('applies the same contact and link decisions to recent donations and top supporters after settlement', () => {
    const { store, db } = createInMemoryWallStoreWithDb()
    const now = 1_760_000_000
    const donations = [
      ['Alice.Dev', 'ASP.NET/C#12', 'published'],
      ['Kudos @WindShare. Wow!', 'Thank you so much @WindShare. Awesome!', 'published'],
      ['Danke @Max. Super!', 'Gracias @Ana. Genial!', 'published'],
      ['Bob', 'You can email alice @example. unusual!', 'pending_review'],
      ['Bob', 'Thanks for your help — my email is alice @example. design for details.', 'pending_review'],
      ['Bob', 'You can email alice @example. live for help.', 'pending_review'],
      ['My email address alice @example. live for help.', 'Thanks', 'pending_review'],
      ['example.net/qr.png', 'Thanks', 'pending_review'],
      ['Bob', 'example.net/login#invite', 'pending_review'],
    ] as const
    for (const [index, [name, remark, visibility]] of donations.entries()) {
      const input = toAfdianCommitInput({
        outTradeNo: String(index), userId: 'donor', status: 2, totalAmount: '10.00', remark, donatedAt: now,
      }, { amountMinor: 1000, currency: 'CNY', minorDigits: 2, knownCurrency: true }, name)
      expect(store.commitDonation(input, now).record.visibility.kind).toBe(visibility)
    }
    const wall = JSON.parse(createWallStoreFromDb(db).getPublicWallSnapshot().json) as PublicWallResponse
    db.close()
    const visible = [
      { displayName: 'Alice.Dev', message: 'ASP.NET/C#12' },
      { displayName: 'Kudos @WindShare. Wow!', message: 'Thank you so much @WindShare. Awesome!' },
      { displayName: 'Danke @Max. Super!', message: 'Gracias @Ana. Genial!' },
    ]
    for (const entries of [wall.entries, wall.topSupporters]) {
      expect(entries.map(({ displayName, message }) => ({ displayName, message })))
        .toEqual(expect.arrayContaining(visible))
      expect(entries).toHaveLength(visible.length)
    }
  })

  it('preserves phone boundaries before compatibility normalization and detects full-width contacts', () => {
    for (const text of [
      '联系电话①138 1234 5678', '手机：＋８６13812345678', '13812345678②',
      '①138\u200D12345678', '①１３８１２３４５６７８', '＋８６１３８１２３４５６７８',
      'ａｌｉｃｅ＠ｅｘａｍｐｌｅ．ｃｏｍ', 'alice＠example.com', 'alice@ma\u200Dil.example.com',
      '①③⑧①②③④⑤⑥⑦⑧', '𝟙𝟛𝟠 𝟙𝟚𝟛𝟜 𝟝𝟞𝟟𝟠', '138﹒1234﹒5678',
      '①138﹒1234﹒5678', '①𝟙𝟛𝟠 𝟙𝟚𝟛𝟜 𝟝𝟞𝟟𝟠',
      'alice﹫example.net', 'alice﹫example.com', 'alice@example﹒org',
    ]) {
      const pending = { kind: 'pending_review', reason: 'pii_detected' }
      expect(classify(text, null), text).toEqual(pending)
      expect(classify(null, text), text).toEqual(pending)
    }
    expect(classify(null, '订单号 20261121138123456789')).toEqual({ kind: 'published' })
  })
})

describe('mobile number boundaries on the public wall', () => {
  it('keeps invisible phone boundaries without treating continuous order numbers as contacts', () => {
    for (const text of [
      '9\u200D13812345678', '13812345678\u200C7', '9\u2063１３８１２３４５６７８',
      '9\uFE0F13\u200D8-1234-5678\u034F7', '①13812345678\u200D9',
    ]) {
      expect(preparePublicSubmission(text, null), text).toMatchObject({ displayName: text, reviewReason: 'pii_detected' })
      expect(preparePublicSubmission(null, text), text).toMatchObject({ message: text, reviewReason: 'pii_detected' })
    }
    for (const text of [
      '订单号 913812345678', '订单号 138123456789', '订单号 9138\u200D12345678', '👩‍💻 订单号 ９13812345678',
    ]) {
      expect(classify(null, text), text).toEqual({ kind: 'published' })
    }
  })

  it('keeps the review decision when display cleanup joins a phone to another digit', () => {
    const { store, db } = createInMemoryWallStoreWithDb()
    const before = store.getPublicWallSnapshot()
    const now = 1_760_000_000
    for (const [raw, shown] of [
      ['9\u200B13812345678', '913812345678'],
      ['13812345678\u200B9', '138123456789'],
    ] as const) {
      for (const field of ['displayName', 'message'] as const) {
        const name = field === 'displayName' ? raw : 'Alice'
        const remark = field === 'message' ? raw : '谢谢'
        const input = toAfdianCommitInput({
          outTradeNo: field + shown, userId: 'donor', status: 2, totalAmount: '10.00', remark, donatedAt: now,
        }, { amountMinor: 1000, currency: 'CNY', minorDigits: 2, knownCurrency: true }, name)
        const { record } = store.commitDonation(input, now)
        expect(record[field]).toBe(shown)
        expect(record.visibility).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
        expect(classify(record.displayName, record.message)).toEqual({ kind: 'published' })
      }
    }
    expect(createWallStoreFromDb(db).getPublicWallSnapshot()).toEqual(before)
    db.close()
  })

  it('uses the cleaned grapheme cutoff for mobile evidence in either field', () => {
    for (const mark of ['\u200B', '\u2060', '\uFEFF', '\u00AD', '\u202E', '\u0000']) {
      const raw = ' \t👩‍💻\n' + mark + '\r\n9' + mark + '１３８\u200D１２３４５６７８'
      const shown = '👩‍💻 9１３８\u200D１２３４５６７８'
      expect(preparePublicSubmission(null, raw)).toMatchObject({ message: shown, reviewReason: 'pii_detected' })
    }
    for (const [field, limit] of [['displayName', MAX_DISPLAY_NAME_CODEPOINTS], ['message', MAX_MESSAGE_CODEPOINTS]] as const) {
      const submit = (value: string) => field === 'displayName'
        ? preparePublicSubmission(value, null)
        : preparePublicSubmission(null, value)
      const prefix = '👩‍💻' + '谢'.repeat(limit - 5)
      const boundary = ' \u200B' + prefix + '9\u200B'
      expect(submit(boundary + '13812345678')).toMatchObject({ [field]: prefix + '91', reviewReason: 'pii_detected' })
      expect(submit(boundary + '1\u200D3812345678')).toMatchObject({ [field]: prefix + '9', reviewReason: null })
      expect(submit(prefix + '谢9\u200B13812345678')).toMatchObject({ [field]: prefix + '谢9', reviewReason: null })
    }
  })
})

describe('contact and link review on the public wall', () => {
  it('reviews contact separators in either field without rewriting the displayed text', () => {
    for (const text of [
      '138  1234  5678', '138\u00A0\u00A01234\u3000 5678', '+86  138 ‑ 1234 – 5678',
      '138‐1234‑5678', '138–1234—5678', '１３８−１２３４−５６７８',
      '138.1234.5678', '+86 138.1234.5678', '１３８．１２３４．５６７８', '138 . 1234 . 5678',
      'alice@example。com', 'bob@mail。example.cn', 'alice＠163。com',
      'alice @example.com', 'alice@ example.com', 'alice @ example.net', 'alice @example. com',
      'alice@example .com', 'alice @ 163 。 com', 'alice＠mail . example.com', 'a+b @ example . org',
      'Alice @Example. Com!', 'contact @example. net thanks', 'alice @example. uk!', 'alice @example. uk thank you',
      'alice @example. ai', 'alice @example. edu', 'alice @example. jp', 'alice @example. de',
      'alice @example. tech', 'alice @example. education', 'alice @ example. edu', 'alice @example . edu',
      'Alice @Example. Com Thanks!', 'thanks @example. edu', 'Thanks @Alice. alice@example.com',
      'Thanks @Alice. bob @example. ai', 'alice @mail. Example.edu', 'Alice @mail. Example.edu',
      'Thanks @mail. example.edu', 'Alice @example. Fr.', 'Email: thanks @example. Cloud.',
      '邮箱：alice @example. Info.', '邮箱：alice @example. Info！', 'alice @example. Online Thanks!',
      '邮箱：alice @example. Cloud.', '邮箱：alice @example. Live 谢谢', 'Email: Alice @Example. Work!',
      'alice @example. Cloud 谢谢', 'alice+news @example. Cloud.', 'Thanks @Bob. Wow! a@example.org',
      'alice @Example. Museum 谢谢！', 'alice @Example. Museum Thanks!', 'alice @EXAMPLE. FR merci!',
      'thanks @example. net for help.', 'Email: thanks @example. me too!',
      'thanks @example. info', 'Alice @example. Net works!', 'alice @example. edu thanks!',
      'alice @example. FR!', 'alice @example. Fr.', 'alice @example. ru thanks!',
      'alice@example.unusual!', 'alice @ example. unusual!', 'Email: alice @example. unusual!',
      'alice @example. us', 'alice @example. us!', 'alice @example. live ❤️', 'alice @example. art',
      'alice @example. us thanks!', 'alice @example. me!', 'alice @example. me for help.',
      'Thanks, alice @example. live', 'Thanks, alice @example. design',
      'Thanks — alice @example. us', 'Thanks — alice @example. museum',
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

  it('keeps explicitly introduced addresses in review even when the suffix starts a sentence', () => {
    for (const text of [
      'Email me at alice @example. live for help.',
      'You can email alice @example. live for help.',
      'You can email alice @example. unusual!', 'Please email a @b. unlisted!',
      'My email address alice @example. unusual!', 'E-mail: alice @studio. unusual for help.',
      'My email address alice @example. live for help.',
      'Email me directly at alice @example. live for help.',
      'Please email alex @studio. design for details.',
      'Thanks for the update, email alex @studio. design for details!',
      'Please email, alice @example. design for details!', 'Email me, use alex @studio. design for details.',
      'Thanks please email alex @studio. design for details.',
      'Thanks — my email is alice @example. design for details.',
      'Thanks — email me, use alex @studio. design for details.',
      'Please email me, use alex @studio. design for details.',
      'Reach me at alice @example. design for details.',
      'Thanks — my email is alice @example. unusual for details.',
      'Thanks my email alice @example. museum for inquiries.',
      'Use the email alice @example. photography to reach me.',
      'Thanks for your help my email alice @example. live for help.',
      'You can contact alex @studio. music to follow up.',
      'My email is alice @example. us if you need help.',
      'Email (work): alice @example. live, happy to help.',
      'Contact me at alice @example. live, happy to help.',
      'My e-mail — alice @example. live, happy to help.',
      'My email alice @example. live for help.',
      '我的邮箱 alice @example. live for help.',
      'Email (work) alice @example. live for help.',
      'E-mail: thanks @team. great work ❤️',
      '我的邮箱是 alice @team. live for help!',
      'Contact via support alex @team. live for details.',
      'You can email us via alex @team. live for details.',
      'My email address is alice @example. live for help.',
      'My email (work) alex @team. us for support.',
      'Email principal alex @team. us pour les détails.',
    ]) {
      for (const variant of [text, text.toUpperCase()]) {
        const pending = { kind: 'pending_review', reason: 'pii_detected' }
        expect(classify(null, variant), variant).toEqual(pending)
        expect(classify(variant, null), variant).toEqual(pending)
      }
    }
  })

  it('publishes ordinary replies regardless of case, punctuation and emoji', () => {
    for (const text of [
      'Kudos @bob. Great work!', 'Kudos @Bob. Great work', 'Cheers @alice. Thanks!',
      'Bravo @sam. It’s great!', 'Merci @luna. Très bien!',
      'Thank you so much @Bob. It works great ❤️', 'Kudos @Alice. Great work, thanks!',
      'Cheers @Bob. Love this ❤️', 'Kudos @Alice. Great work, team!', 'Thanks @Bob. Me too!',
      'Love email UI @Max. Great job!',
      'Email works! Kudos @Bob. Great work!', 'Kudos @Sam. I ❤️ WindShare', 'Cheers @Bob. Nice, very useful!',
      'Thanks for fixing email notifications for us @Bob. Great work!',
      'Kudos @Bob. Wow!', 'Kudos @Bob. Me too!', 'Cheers @Sam. Yay!',
      'Bravo @Mira. Wow!', 'Merci @Kai. Me too!', 'Danke @Nia. Super, merci ❤️',
      'Bravo @Mira. Cool ❤️', 'Merci @Kai. Me too',
      'Kudos @Bob. Awesome!', 'Bravo @Mira. Awesome!',
      'Kudos @Alice. Great!', 'Kudos @Alicia. Great!', 'Kudos @WindShare. Wow!',
      'Thank you so much @WindShare. Awesome!', 'Thanks @Bob. Live long and prosper!',
      'Nice work @Contributors. Fantastic!',
      'Gracias @Contributors. Buen trabajo', 'Danke @Bob. Sehr hilfreich.',
      'Gracias @Ana. Genial!', 'Danke @Max. Super!', 'Awesome @Bob. Thanks!',
      'alice @example. unusual!', 'Thank you so much @WindShare. Wow!',
    ]) {
      for (const variant of [text, text.toLowerCase(), text.toUpperCase()]) {
        expect(classify(null, variant), variant).toEqual({ kind: 'published' })
        expect(classify(variant, null), variant).toEqual({ kind: 'published' })
      }
    }
  })

  it('preserves feedback while reviewing a clipped field that still looks like an introduced address', () => {
    for (const text of [
      'Love the email sharing feature @Bob. Great work!',
      'Love the email feature @Bob. Great work!', 'Thanks for adding email support @Bob. Great work!',
      'The email sharing feature @Bob. Great work!', 'Love the email feature @Team. Great work.',
      'I love your email feature @Bob. Great work!', 'Thanks for email support, nice work @Team. It works!',
    ]) {
      for (const variant of [text, text.toLowerCase(), text.toUpperCase()]) {
        expect(classify(null, variant), variant).toEqual({ kind: 'published' })
        expect(classify(variant, null), variant).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
      }
    }
  })

  it('applies the same reply rules without recognizing the language of the greeting', () => {
    for (const greeting of ['Danke', 'Kudos', 'Grazie', 'Bravo', 'Merci', 'Cheers', 'ObriGaDo']) {
      for (const reply of ['Wow!', 'Cool ❤️', 'Great work!', 'Me too!']) {
        const text = `${greeting} @Max. ${reply}`
        expect(classify(null, text), text).toEqual({ kind: 'published' })
        expect(classify(text, null), text).toEqual({ kind: 'published' })
      }
    }
  })

  it('treats a reaction after a mention consistently across punctuation and handle length', () => {
    for (const handle of ['Jo', 'Alicia', 'WindShare']) {
      for (const ending of ['', '.', '!', ' ❤️']) {
        for (const text of [
          `Nice work @${handle}. Great${ending}`,
          `Danke @${handle}. Super${ending}`,
          `Thank you so much @${handle}. It works great${ending}`,
        ]) {
          expect(classify(null, text), text).toEqual({ kind: 'published' })
          expect(classify(text, null), text).toEqual({ kind: 'published' })
        }
      }
    }
  })

  it('keeps spaced addresses in review across changes to domain case and trailing prose', () => {
    for (const host of ['example', 'Example', 'EXAMPLE']) {
      for (const tail of ['', ' 谢谢', ' 谢谢！', ' Thanks!']) {
        const text = `alice @${host}. Cloud${tail}`
        const pending = { kind: 'pending_review', reason: 'pii_detected' }
        expect(classify(null, text), text).toEqual(pending)
        expect(classify(text, null), text).toEqual(pending)
      }
    }
  })

  it('keeps a sentence following a mention separate from an email domain', () => {
    for (const text of [
      'Thanks @Alice. Great work!', 'Thanks @WindShare. Love it!', 'thanks @bob. well done!',
      'Thanks @Alice. Cheers.', 'Thanks @Alice. awesome', 'Thank you @Bob. So helpful!', 'Kudos @Alice. Thanks!',
      'Thanks @Alice. I love it!', 'Thank you @Bob. You made my day!', 'Thank you @Bob. It works great!',
      'Kudos @Alice. well done!', 'Bravo @Bob. It works!', 'Cheers @Sam. It’s great!',
      'Thanks @Bob. I ❤️ WindShare', 'Thank you @Bob. so good!',
      'Thanks @Bob. Wow!', 'Thank you @Bob. Hi!', 'Thanks @Bob. Yay!', 'kudos @Alice. great work!',
    ]) {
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
      '邮箱：alice @example. t.me/group', 'Email: alice @example. https://example.test',
      'Thanks @Alice. t.me/group', '138.1234.5678 example.org', 'alice﹫example.com example.io/x.pdf',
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

  it('retains link boundaries next to list markers and keeps email domains masked', () => {
    const link = { kind: 'pending_review', reason: 'url_detected' }
    for (const text of [
      '①t.me/group', '①telegram.me/team', '①wa.me/12345', '①www.example.ai',
      '①ｔ．ｍｅ/group', 'Ⓐt.me/group', 'Ⅲt.me/group', 'ⁱt.me/group',
    ]) {
      expect(classify(text, null), text).toEqual(link)
      expect(classify(null, text), text).toEqual(link)
    }
    expect(classify(null, 'alice@example.org ①t.me/group')).toEqual(link)
    expect(classify(null, '①alice＠www.example.org')).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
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

describe('contact review at the public display limit', () => {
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
    const throughPeriod = 'alice @example.'
    const shownEmail = 'You can email alice @example. unusual'
    const samples = [
      { prefix: '👩‍💻' + '谢'.repeat(127), contact: '13812345678', shown: '1381234567' },
      { prefix: '👨‍👩‍👧‍👦' + '谢'.repeat(122), contact: 'bob@example.cn', shown: 'bob@example' },
      { prefix: '…' + '谢'.repeat(129), contact: '１３８１２３４５６７８', shown: '１３８１２３４５６７' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 12), contact: '138  1234  5678', shown: '138  1234  5' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 11), contact: '138‑1234‑5678', shown: '138‑1234‑56' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 13), contact: 'alice@example。com', shown: 'alice@example' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 11), contact: '138.1234.5678', shown: '138.1234.56' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 6) + '9\u200D', contact: '13812345678', shown: '1381' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 15), contact: 'alice\n@ example . com', shown: 'alice @ example' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 14), contact: 'alice @example. edu', shown: 'alice @example' },
      ...['alice @mail', 'alice @mail.'].map(shown => ({
        prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - shown.length), contact: 'alice @mail. example.com', shown,
      })),
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - shownEmail.length), contact: shownEmail + ' for help.', shown: shownEmail },
      ...['com/help', 'live'].map(tail => ({
        prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - throughPeriod.length), contact: throughPeriod + ' ' + tail, shown: throughPeriod,
      })),
      ...['Email me at a', 'Email me at alice @example.', 'Email me at alice @example. live'].map(shown => ({
        prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - shown.length), contact: 'Email me at alice @example. live for help.', shown,
      })),
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 14), contact: 'alice @example. Info!', shown: 'alice @example' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 20), contact: 'Email: thanks @mail. example.edu', shown: 'Email: thanks @mail.' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 17), contact: 'Thanks @Bob. information!', shown: 'Thanks @Bob. info' },
      ...['邮箱：alice @example', '邮箱：alice @example. Clo', '邮箱：alice @example. Cloud'].map(shown => ({
        prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - shown.length), contact: '邮箱：alice @example. Cloud.', shown,
      })),
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 10), contact: '①③⑧①②③④⑤⑥⑦⑧', shown: '①③⑧①②③④⑤⑥⑦' },
      { prefix: '…' + '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 2), contact: 'a﹫example.net', shown: 'a' },
      { prefix: '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 5) + '①', contact: '𝟙𝟛𝟠𝟙𝟚𝟛𝟜𝟝𝟞𝟟𝟠', shown: '𝟙𝟛𝟠𝟙' },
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

  it('keeps visible contact evidence independent of prose beyond either display limit', () => {
    for (const tail of ['邮箱：alice @example. Cloud', 'alice @example. Cloud']) {
      const name = tail.padStart(MAX_DISPLAY_NAME_CODEPOINTS, '谢')
      const note = tail.padStart(MAX_MESSAGE_CODEPOINTS, '谢')
      for (const extra of ['', '.', ' 谢谢', ' Thanks!']) {
        expect(preparePublicSubmission(name + extra, null)).toMatchObject({
          displayName: name, reviewReason: 'pii_detected',
        })
        expect(preparePublicSubmission(null, note + extra)).toMatchObject({
          message: note, reviewReason: 'pii_detected',
        })
      }
    }
  })

  it.each(['You can email', 'My email address', 'Email me directly at'])(
    'keeps addresses introduced by "%s" in review despite hidden prose',
    prompt => {
      const prefix = prompt + ' '
      for (const address of ['alice @example. unusual', 'a @b. test']) {
        expectWallCut(prefix, address + ' for help.', null)
        for (let end = 1; end < address.length; end++) {
          expectWallCut(prefix + address.slice(0, end), address.slice(end) + ' for help.', 'pii_detected')
        }
        for (const hidden of ['', ' for help.', ' Thanks!', 'ly for details.']) {
          expectWallCut(prefix + address, hidden, 'pii_detected')
        }
      }
    },
  )

  it('only uses the visible reply to interpret feedback about email', () => {
    const text = 'Love the email feature @Team. Great work.'
    const candidateStart = text.indexOf('feature')
    const replyStart = text.indexOf('work.')
    for (let end = 1; end <= text.length; end++) {
      const pending = end > candidateStart && end <= replyStart
      expectWallCut(text.slice(0, end), text.slice(end), pending ? 'pii_detected' : null)
    }
  })

  it('never uses hidden punctuation, prose or a longer word to dismiss a visible mailbox', () => {
    for (const shown of [
      'alice @example. design', 'You can email a @b. design',
      '。Thanks my email a @b. design', '。Thanks for your help — my email is alice @example. design',
    ]) {
      for (const hidden of ['', '!', ' for details.', 'er for details.']) {
        expectWallCut(shown, hidden, 'pii_detected')
      }
    }
  })

  it('keeps a complete visible domain in review when its reaction is clipped', () => {
    for (const mention of ['Kudos @WindShare.', 'Bravo @Mira.', 'Danke @Max.']) {
      const text = mention + ' Wow!'
      for (let end = 1; end <= text.length; end++) {
        const shown = text.slice(0, end)
        const hidden = text.slice(end)
        expectWallCut(shown, hidden, hidden === '!' ? 'pii_detected' : null)
      }
    }
  })

  it('preserves the distinction between replies and addresses at every display cutoff', () => {
    for (const [context, text, reviewReason] of [
      ['', 'Kudos @Bob. Great work!', null],
      ['', 'Thank you so much @WindShare. Awesome!', null],
      ['', 'Thank you so much @Bob. It works!', null],
      ['', 'Thanks @Bob. Me too!', null],
      ['', 'Kudos @Bob. Me too!', null],
      ['', 'alice @example. live', 'pii_detected'],
      ['', 'alice @example. live for help!', 'pii_detected'],
      ['', 'alice @example. design for details.', 'pii_detected'],
      ['Thanks for your help, ', 'alice @example. live for help.', 'pii_detected'],
      ['Thanks for your help — ', 'alice @example. design for details.', 'pii_detected'],
      ['Thanks please email ', 'alice @example. museum for details.', 'pii_detected'],
      ['', 'Nice work @WindShare. Great.', null],
      ['', 'Danke @Max. Super!', null],
      ['Thanks for your help — email me, use ', 'alex @studio. design for details.', 'pii_detected'],
      ['', 'alice @example. Cloud.', 'pii_detected'],
      ['', 'alice @example. com @Bob. Great work!', 'pii_detected'],
      ['Email me at ', 'alice @example. live for help.', 'pii_detected'],
      ['You can email ', 'alice @example. live for help.', 'pii_detected'],
      ['You can email ', 'alice @example. unusual!', 'pii_detected'],
      ['My email address ', 'alice @example. live for help.', 'pii_detected'],
      ['Email me directly at ', 'alice @example. live for help.', 'pii_detected'],
      ['You can email ', 'alice @example. design for details.', 'pii_detected'],
      ['Email: ', 'alice @example. live @example.org', 'pii_detected'],
      ['Email (work): ', 'alice @example. live, happy to help.', 'pii_detected'],
    ] as const) {
      for (let end = 1; end <= text.length; end++) {
        expectWallCut(context + text.slice(0, end), text.slice(end), reviewReason)
      }
    }
  })

  it('applies a contact prompt only once the address enters the visible field', () => {
    const prompt = 'Thanks for the help please email '
    const address = 'alex @studio. design for details.'
    expectWallCut(prompt, address, null)
    expectWallCut(prompt + 'a', address.slice(1), 'pii_detected')
    expectWallCut('Thanks please email ', address, null)
    expectWallCut('Thanks please email a', address.slice(1), 'pii_detected')
  })

  it('reviews a separate contact only once it enters the displayed text', () => {
    for (const mention of ['Thanks @Bob.', 'Kudos @Bob.']) {
      for (const tail of ['Great work!', 'https://example.org', 't.me/group']) {
        expectWallCut(mention, ' ' + tail, null)
      }
      for (const contact of [
        'bob@example.org', 'me @example.org', 'me @example. org', 'bob.smith+tag@example.org',
        '13812345678', '138.1234.5678',
      ]) {
        expectWallCut(mention, ' ' + contact, null)
        expectWallCut(mention + ' ' + contact[0], contact.slice(1), 'pii_detected')
      }
    }
  })

  it('checks clipped names but does not hold messages for wholly discarded content', () => {
    const prefix = '赞'.repeat(MAX_DISPLAY_NAME_CODEPOINTS - 3)
    for (const contact of ['138.1234.5678', 'alice @ example . net', 'alice @mail. example.com']) {
      expect(classify(prefix + contact, '谢谢')).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
    }
    const name = '👩‍💻' + '赞'.repeat(19) + '13812345678'
    expect(classify(name, '谢谢')).toEqual({ kind: 'pending_review', reason: 'pii_detected' })
    expect(classify(name, 'example.com')).toEqual({ kind: 'pending_review', reason: 'url_detected' })
    const boundary = '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 2) + '9\u200D'
    expect(preparePublicSubmission(null, boundary + '13812345678')).toMatchObject({ message: boundary, reviewReason: null })
    const visible = '𝐀' + '谢'.repeat(MAX_MESSAGE_CODEPOINTS - 1)
    for (const tail of [
      '13812345678', '138  1234‑5678', '138.1234.5678', 'bob@example.cn', 'bob@example。cn',
      'bob @ example . cn', 'https://example.com', '谢谢', 'alice @example. edu', '𝟙𝟛𝟠𝟙𝟚𝟛𝟜𝟝𝟞𝟟𝟠',
    ]) {
      expect(preparePublicSubmission(null, visible + tail)).toMatchObject({ message: visible, reviewReason: null })
    }
  })
})
