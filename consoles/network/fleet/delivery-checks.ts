import type { DirectoryRevision } from '../model'

const FIRST_CHECK_MS = 3_000
const SECOND_CHECK_MS = 10_000

type ReadDirectory = () => Promise<DirectoryRevision | undefined>

function pending(directory: DirectoryRevision | undefined, digest: string) {
  return directory?.digest === digest && directory.kv_delivery.state === 'pending'
}

// Both routes observe one signed head. Only a local management receipt can
// open a new window, never a poll, a policy save or a return to the page.
export function deliveryChecks(
  visibility: Pick<Document, 'hidden' | 'addEventListener' | 'removeEventListener'> = document,
) {
  let target: string | undefined
  let timer: ReturnType<typeof setTimeout> | undefined
  let read: ReadDirectory | undefined

  function stop() {
    clearTimeout(timer)
    target = undefined
    visibility.removeEventListener('visibilitychange', stop)
  }

  async function check(digest: string, attempt: 1 | 2) {
    if (!read || target !== digest || visibility.hidden) return
    const directory = await read()
    if (target !== digest) return
    console.debug({
      event: 'directory_delivery_rechecked', digest, attempt,
      observed_digest: directory?.digest, state: directory?.kv_delivery.state ?? 'no_observation',
    })
    if (attempt === 2 || !pending(directory, digest)) return stop()
    // Start the second delay after the first response, even on a slow link.
    timer = setTimeout(() => void check(digest, 2), SECOND_CHECK_MS)
  }

  return {
    start({ digest, kv_delivery }: DirectoryRevision) {
      stop()
      if (visibility.hidden || kv_delivery.state !== 'pending') return
      target = digest
      visibility.addEventListener('visibilitychange', stop)
      timer = setTimeout(() => void check(digest, 1), FIRST_CHECK_MS)
    },
    observe(head: DirectoryRevision, visibleRead: ReadDirectory | undefined) {
      read = visibleRead
      if (target && (!read || !pending(head, target))) stop()
    },
    stop,
  }
}
