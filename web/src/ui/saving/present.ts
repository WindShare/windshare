import type { ReceiveBlockReason, SaveFailureReason, SaveUnavailableReason } from '../../application/receive/contracts'
import type { ChooseArtifactIntent } from '../controller/failures'
import { presentReceiveReason } from '../experience/receive-reason'
import type { Breadcrumb, SelectionDraft } from '../model'
import type { Language } from '../preferences/model'
import { formatBytes } from '../progress-presentation'
import { receiverCopy } from '../locales/receiver'
import { PORTABLE_MAX_MIB, type ArtifactChoice, type ArtifactOffers, type ZipOffer } from '../../output/model/offers'
import type {
  SavingActionPresentation,
  SavingChoice,
  SavingOutcome,
  SavingOutcomeKind,
  SavingPresentationTransition,
} from './model'

const GIBIBYTE = 1024n * 1024n * 1024n

// Losing an in-flight file to a browser crash becomes costly on large direct downloads.
export const LARGE_DIRECT_DOWNLOAD_GUIDANCE_BYTES = 2n * GIBIBYTE

interface SavingRequest {
  readonly offers: ArtifactOffers | null
  readonly actionLabel?: string
  readonly scope?: SelectionDraft['scope']
  readonly intent?: ChooseArtifactIntent
  readonly blockedBy?: ReceiveBlockReason | null
  readonly localChoice?: Readonly<{ choiceId: string; reason: ReceiveBlockReason | null }> | null
}

type PrimaryAction = Pick<SavingRequest, 'intent' | 'scope' | 'actionLabel'>

function choiceBlockedReason(choice: ArtifactChoice, input: SavingRequest): ReceiveBlockReason | null {
  if (input.localChoice != null && choice.choiceId === input.localChoice.choiceId) {
    return input.localChoice.reason
  }
  return input.blockedBy ?? null
}

export function presentSavingActions(input: SavingRequest, language: Language = 'en'): SavingActionPresentation {
  const offers = input.offers
  if (offers === null || offers.kind !== 'ready') return unavailable(input, language)

  const choices = [offers.primary, ...offers.alternatives]
  const primaryBlockedBy = choiceBlockedReason(offers.primary, input)
  const disabledReason = presentReceiveReason(primaryBlockedBy, language)
  const primary = savingChoice(offers.primary, disabledReason, language, input)
  const alternatives = groupOutcomes(choices, input, language)
  let reason = 'eligible-route'
  if (primary.outcome === 'original-file') reason = 'original-file-default'
  if (primary.outcome === 'folder') reason = 'hierarchy-preserving-default'
  if (offers.primary.archive?.kind === 'single-file') reason = 'browser-compatible-archive'

  return Object.freeze({
    primary,
    alternatives,
    hasAlternatives: offers.alternatives.length > 0,
    disabledReason,
    retry: false,
    recoveryNotice: directRecoveryNotice(offers.primary, offers.alternatives, language),
    desktopGuidance: null,
    recommendation: null,
    transition: transition(offers, primary, reason, primaryBlockedBy),
  })
}

function isLargeDirectDownload(choice: ArtifactChoice): boolean {
  return choice.estimatedBytes >= LARGE_DIRECT_DOWNLOAD_GUIDANCE_BYTES
}

function directCrashNotice(choice: ArtifactChoice, language: Language): string {
  const t = receiverCopy[language].saving
  return choice.artifact.singleFileId !== undefined ? t.directFileCrashNotice : t.directFolderCrashNotice
}

function directRecoveryNotice(
  primary: ArtifactChoice,
  alternatives: readonly ArtifactChoice[],
  language: Language,
): string | null {
  if (primary.backend !== 'fsa') return null
  // Without a menu, even small downloads have no other place to explain crash recovery.
  if (alternatives.length > 0 && !isLargeDirectDownload(primary)) return null
  if (primary.artifact.singleFileId === undefined && alternatives.some(choice => choice.resumeSupport === 'continuous')) {
    return receiverCopy[language].saving.directLargeFolderNotice
  }
  return directCrashNotice(primary, language)
}

function groupOutcomes(
  choices: readonly ArtifactChoice[],
  input: SavingRequest,
  language: Language,
): readonly SavingOutcome[] {
  const result: SavingOutcome[] = []
  // Lead with whichever outcome family currently owns the primary recommendation.
  const kinds = [...new Set(choices.map(outcome))]
  for (const kind of kinds) {
    const [primary, ...remaining] = choices.filter(choice => outcome(choice) === kind)
    if (primary === undefined) continue
    const alternatives = remaining
      .map(choice => savingChoice(choice, presentReceiveReason(choiceBlockedReason(choice, input), language), language))
    result.push(Object.freeze({
      kind,
      label: outcomeLabel(kind, language),
      primary: savingChoice(primary, presentReceiveReason(choiceBlockedReason(primary, input), language), language),
      alternatives: Object.freeze(alternatives),
    }))
  }
  return Object.freeze(result)
}

function savingChoice(
  choice: ArtifactChoice,
  disabledReason: string | null,
  language: Language,
  action?: PrimaryAction,
): SavingChoice {
  const kind = outcome(choice)
  const copy = routeCopy(choice, language)
  return Object.freeze({
    choice,
    label: choiceLabel(choice, language, action),
    outcome: kind,
    summary: copy.summary,
    detail: copy.detail,
    badges: Object.freeze(copy.badges),
    notes: Object.freeze(copy.notes),
    disabledReason,
  })
}

export function choiceLabel(
  choice: ArtifactChoice,
  language: Language,
  action?: PrimaryAction,
): string {
  const t = receiverCopy[language].saving
  if (choice.archive !== undefined && action !== undefined) {
    if (action.intent === 'redownload') return t.downloadZipAgain
    if (action.scope === 'selected') return t.downloadScopeZip(t.downloadSelected)
    if (choice.archive.kind === 'single-file' || action.actionLabel === undefined) return t.downloadZip
    return t.downloadScopeZip(action.actionLabel)
  }
  if (action?.actionLabel !== undefined) return action.actionLabel
  switch (outcome(choice)) {
    case 'original-file':
      return choice.backend === 'opfs' ? t.resumableDownload : t.downloadOriginal
    case 'folder':
      return t.saveFolder
    case 'zip':
      return choice.backend === 'opfs' ? t.downloadZip : t.quickZip
  }
}

function resumeBadge(
  resumeSupport: ArtifactChoice['resumeSupport'],
  t: typeof receiverCopy.en.saving,
): string {
  switch (resumeSupport) {
    case 'continuous':
      return t.crashRecovery
    case 'pause':
      return t.pauseResume
    case 'none':
      return t.noResume
  }
}

function routeCopy(
  choice: ArtifactChoice,
  language: Language,
): Readonly<{ summary: string; detail: string; badges: string[]; notes: string[] }> {
  const t = receiverCopy[language].saving
  const resume = resumeBadge(choice.resumeSupport, t)
  if (choice.artifactKind === 'zip-archive') {
    const workspace = choice.backend === 'opfs'
    const summary = zipSummary(choice.archive, workspace, t)
    return {
      summary,
      detail: summary,
      badges: workspace ? [t.saferForLong, resume, t.singleZip] : [t.quick, t.singleZip, resume],
      notes: [workspace ? t.clearingData : t.tabCancels],
    }
  }
  if (choice.backend === 'fsa') {
    const singleFile = choice.artifact.singleFileId !== undefined
    return {
      summary: singleFile ? t.directFileSummary : t.directFolderSummary,
      detail: singleFile ? t.directFileDetail : t.directFolderDetail,
      badges: [singleFile ? t.directWrite : t.keepsFolders, resume],
      notes: [t.directPause],
    }
  }
  if (choice.backend === 'opfs') {
    return {
      summary: t.workspaceFile,
      detail: t.workspaceFileDetail,
      badges: [t.saferForLong, resume],
      notes: [t.clearingData],
    }
  }
  return {
    summary: t.portableFile,
    detail: t.portableFile,
    badges: [t.quick, resume],
    notes: [t.tabCancels],
  }
}

function zipSummary(archive: ZipOffer, workspace: boolean, t: typeof receiverCopy.en.saving): string {
  if (archive.kind === 'single-file') {
    const space = formatBytes(archive.peakDiskBytes)
    return workspace ? t.workspaceApkZip(space) : t.portableApkZip(space)
  }
  const space = archive.peakDiskBytes === null ? null : formatBytes(archive.peakDiskBytes)
  return workspace ? t.workspaceZip(space) : t.portableZip(PORTABLE_MAX_MIB, space)
}

function outcome(choice: ArtifactChoice): SavingOutcomeKind {
  if (choice.artifactKind === 'directory-tree') return 'folder'
  return choice.artifactKind === 'zip-archive' ? 'zip' : 'original-file'
}

function outcomeLabel(kind: SavingOutcomeKind, language: Language): string {
  const t = receiverCopy[language].saving
  if (kind === 'original-file') return t.original
  return kind === 'folder' ? t.folderResult : t.zipResult
}

export function saveFailureDescription(
  reason: SaveFailureReason,
  saving: typeof receiverCopy.en.saving,
): string {
  switch (reason) {
    case 'folder-picker-unavailable': return saving.folderPickerUnavailable
    case 'folder-not-selected': return saving.folderNotSelected
    case 'resumable-storage-full': return saving.resumableStorageFull
    case 'resumable-storage-unavailable': return saving.resumableStorageUnavailable
  }
}

export function saveRetryTarget(choice: ArtifactChoice, language: Language, breadcrumbs?: readonly Breadcrumb[]) {
  const { singleFileId, singleFilePath: path } = choice.artifact
  if (singleFileId === undefined) return null
  const name = path?.at(-1) ?? choice.suggestedName
  const outputName = choice.suggestedName === name ? null : choice.suggestedName
  // Preview errors are already scoped to the open file. Share banners can outlive navigation.
  if (breadcrumbs === undefined || !path?.length) return { source: name, outputName }

  // The first breadcrumb represents the synthetic share root, absent from catalog paths.
  const directory = breadcrumbs.slice(1)
  const sameDirectory = directory.length === path.length - 1 && directory.every((crumb, i) => crumb.name === path[i])
  const source = sameDirectory ? name : [receiverCopy[language].browse.sharedFiles, ...path].join('/')
  return { source, outputName }
}

export function saveMethodSwitchNotice(choice: ArtifactChoice, language: Language): string | null {
  switch (choice.backend) {
    case 'portable':
      return choice.archive?.kind === 'tree'
        ? routeCopy(choice, language).summary
        : receiverCopy[language].saving.quickRetryNotice
    case 'opfs':
      // Export needs another copy even when the probe has seen no file contents yet.
      return routeCopy(choice, language).summary
    case 'fsa':
      // The failed workspace may still appear in the menu until its quota estimate refreshes.
      return isLargeDirectDownload(choice) ? directCrashNotice(choice, language) : null
  }
}

export function presentSaveUnavailable(
  reason: SaveUnavailableReason,
  saving: typeof receiverCopy.en.saving,
): Readonly<{ description: string; desktopGuidance: string | null }> {
  if (reason === 'storage-full') {
    return { description: saving.storageFull, desktopGuidance: saving.desktopGuidance }
  }
  if (reason === 'portable-limit-exceeded') {
    return { description: saving.tooLarge, desktopGuidance: saving.desktopGuidance }
  }
  // `no-safe-destination` is not a size or quota limit, so size-based desktop guidance would mislead.
  return { description: saving.cannotSave, desktopGuidance: null }
}

function unavailable(input: SavingRequest, language: Language): SavingActionPresentation {
  const t = receiverCopy[language].saving
  const offers = input.offers
  const reason = offers === null ? 'confirming' : offers.kind
  const unavailableOffer = offers?.kind === 'unavailable' ? presentSaveUnavailable(offers.reason, t) : null
  const copy = unavailableOffer?.description ?? unavailableDescription(offers, language)
  const terminalConnection = input.blockedBy === 'shareEnded' || input.blockedBy === 'relayAccessDenied' || input.blockedBy === 'connectionUnavailable'
  return Object.freeze({
    primary: null,
    alternatives: Object.freeze([]),
    hasAlternatives: false,
    disabledReason: presentReceiveReason(input.blockedBy ?? null, language) ?? copy,
    retry: reason === 'retry-required' && !terminalConnection,
    recoveryNotice: null,
    desktopGuidance: unavailableOffer?.desktopGuidance ?? null,
    recommendation: null,
    transition: transition(offers, null, reason, input.blockedBy),
  })
}

function unavailableDescription(offers: ArtifactOffers | null, language: Language): string {
  const t = receiverCopy[language].saving
  if (offers?.kind === 'selection-empty') return t.selectToDownload
  if (offers?.kind === 'retry-required') return t.confirmFailed
  return t.preparingOptions
}

function transition(
  offers: ArtifactOffers | null,
  primary: SavingChoice | null,
  reason: string,
  blockedBy?: ReceiveBlockReason | null,
): SavingPresentationTransition {
  const choiceId = primary?.choice.choiceId ?? null
  return Object.freeze({
    name: 'receiver.saving.recommendation',
    projection_epoch: offers?.epoch ?? null,
    choice_id: choiceId,
    outcome: primary?.outcome ?? null,
    reason,
    fingerprint: [offers?.selectionKey, choiceId, reason, blockedBy].join(':'),
  })
}

export function compareSavingTransition(
  previous: SavingPresentationTransition | null,
  current: SavingPresentationTransition,
): SavingPresentationTransition | null {
  return previous?.fingerprint === current.fingerprint ? null : current
}
