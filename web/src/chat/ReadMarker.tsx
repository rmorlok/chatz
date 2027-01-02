import { useEffect, useEffectEvent, useRef } from 'react'
import { ApiError, markSeen } from './api'
import type { Detail } from './types'

/** Acknowledge a saved version only after the end of this branch is on screen.
 * Streaming changes the preview cursor, which must never trigger a write. */
export function ReadMarker({ detail, paused, csrf, refreshList, onUnauthorized }: {
  detail: Detail, paused: boolean, csrf: string, refreshList: () => void, onUnauthorized: () => void
}) {
  const end = useRef<HTMLDivElement>(null)
  const acknowledged = useRef(0n)
  const branch = detail.branches.find(b => b.id === detail.branchId)!
  const last = BigInt(branch.lastEventSeq)
  const seen = BigInt(branch.seenThrough)
  const submit = useEffectEvent(async (signal: AbortSignal) => {
    try {
      const result = await markSeen(detail, csrf, signal)
      if (signal.aborted) return
      acknowledged.current = BigInt(result.seenThrough)
      refreshList()
    } catch (err) {
      if (signal.aborted) return
      if (err instanceof ApiError && [401, 403].includes(err.status)) onUnauthorized()
      // If the read failed, leave the unread indicator for the next visit.
    }
  })

  useEffect(() => {
    if (paused || seen >= last || acknowledged.current >= last) return
    const controller = new AbortController()
    const observer = new IntersectionObserver(entries => {
      if (entries.at(-1)?.isIntersecting && !document.hidden && !controller.signal.aborted) {
        observer.disconnect()
        void submit(controller.signal)
      }
    })
    observer.observe(end.current!)
    return () => {
      observer.disconnect()
      controller.abort()
    }
  }, [last, seen, paused])
  return <div ref={end} className="read-marker" aria-hidden />
}
