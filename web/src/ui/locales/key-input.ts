import type { Language } from '../preferences/model'
import { keyInput as en } from './en/key-input'
import { keyInput as zh } from './zh-CN/key-input'

export const keyInputCopy = { en, 'zh-CN': zh } satisfies Record<Language, typeof en>

export type KeyInputCopy = typeof en
