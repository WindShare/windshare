// With two parents the fallback can identify the original cancellation even
// when a listener on that parent synchronously aborts the other one.
type Parents = readonly [AbortSignal, (AbortSignal | undefined)?]

/** The signal belongs to this operation. Don't retain it after the promise settles. */
export function withAbortSignals<T>(
  parents: Parents,
  operation: (signal: AbortSignal) => Promise<T>,
): Promise<T> {
  const signal = combinedParent(parents)
  if (signal !== undefined) return operation(signal)
  return withForwardedAbort(parents, operation)
}

async function withForwardedAbort<T>(parents: Parents, operation: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const linked = forwardAbort(parents)
  try {
    return await operation(linked.signal)
  } finally {
    linked.unlink()
  }
}

/** A child can abort independently. Unlink it on completion without cancelling its parents. */
export function linkAbortSignals(...parents: Parents) {
  const signal = combinedParent(parents)
  return forwardAbort(signal === undefined ? parents : [signal])
}

function combinedParent([first, second]: Parents): AbortSignal | undefined {
  if (second === undefined || second === first) return first
  // Native composition fixes the reason before any parent listener can cancel a sibling.
  return typeof AbortSignal.any === 'function' ? AbortSignal.any([first, second]) : undefined
}

function forwardAbort(parents: Parents) {
  const controller = new AbortController()

  function unlink(): void {
    for (const parent of parents) parent?.removeEventListener('abort', onAbort)
  }

  function abort(reason?: unknown): void {
    unlink()
    controller.abort(reason)
  }

  function onAbort(this: AbortSignal): void {
    const earlier = parents.find(parent => parent !== this && parent?.aborted)
    abort((earlier ?? this).reason)
  }

  for (const parent of parents) {
    if (parent === undefined) continue
    if (parent.aborted) {
      abort(parent.reason)
      break
    }
    parent.addEventListener('abort', onAbort)
  }
  return { signal: controller.signal, abort, unlink }
}
