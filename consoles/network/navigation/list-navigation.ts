import { useLayoutEffect, useRef, useState } from 'react'

export function useListNavigation(showList: boolean) {
  const [visitedList, setVisitedList] = useState(showList)
  const origin = useRef<{ top: number; focus: Element | null } | null>(null)
  if (showList && !visitedList) setVisitedList(true)
  useLayoutEffect(() => {
    if (!showList || !origin.current) return
    const { top, focus } = origin.current
    const frame = requestAnimationFrame(() => {
      origin.current = null
      // The route heading receives focus first. A refresh may have removed
      // the original row while the detail was open.
      if (focus instanceof HTMLElement && focus.isConnected) focus.focus({ preventScroll: true })
      window.scrollTo(0, top)
    })
    return () => cancelAnimationFrame(frame)
  }, [showList])
  // Deep links fetch only their detail. A previously opened list retains its pages and position.
  function leaving() {
    origin.current = { top: window.scrollY, focus: document.activeElement }
  }
  function back(fallback: string) {
    // A direct entry has no known parent in this tab's history.
    if (origin.current) history.back()
    else location.replace(fallback)
  }
  return { visitedList, leaving, back }
}
