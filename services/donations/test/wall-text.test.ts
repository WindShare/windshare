import { describe, expect, it } from 'vitest'
import {
  MAX_DISPLAY_NAME_CODEPOINTS,
  MAX_MESSAGE_CODEPOINTS,
  MIN_PUBLIC_USD_MINOR,
  defaultDonationConfig,
} from '../src/model'
import { sanitizeAndTruncatePlainText } from '../src/sanitize'
import { determineInitialVisibility } from '../src/wall/visibility'
import { createInMemoryWallStoreWithDb, createWallStoreFromDb } from './wall-harness'

const publicDonation = {
  amountMinor: MIN_PUBLIC_USD_MINOR,
  currency: 'USD',
  isPublic: true,
  config: defaultDonationConfig(),
}

function classify(displayName: string | null, message: string | null) {
  return determineInitialVisibility({
    ...publicDonation,
    displayName: sanitizeAndTruncatePlainText(displayName, MAX_DISPLAY_NAME_CODEPOINTS),
    message: sanitizeAndTruncatePlainText(message, MAX_MESSAGE_CODEPOINTS),
  })
}

describe('public wall text', () => {
  it('sends common bare domains to review in either field without requiring a URL scheme', () => {
    for (const text of [
      'example.com/ad', '支持：Donate.Example.CN！', '（ＥＸＡＭＰＬＥ．ＯＲＧ）',
      'example.net', 'Node.js 和 example.com', 't.me/channel', 'bit.ly/a',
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

  it('keeps automatic checks active with either manual review setting across storage restarts', () => {
    const { store, db } = createInMemoryWallStoreWithDb()
    expect(store.getConfig()).toEqual(defaultDonationConfig())
    store.patchConfig({ requireManualReview: true })
    const restarted = createWallStoreFromDb(db)
    const config = restarted.getConfig()
    expect(config.requireManualReview).toBe(true)
    const input = { ...publicDonation, config, displayName: '李明', message: 'Thank you!' }
    expect(determineInitialVisibility(input)).toEqual({ kind: 'pending_review', reason: 'moderation_mode' })
    expect(determineInitialVisibility({ ...input, message: 'example.com' }))
      .toEqual({ kind: 'pending_review', reason: 'url_detected' })
  })
})
