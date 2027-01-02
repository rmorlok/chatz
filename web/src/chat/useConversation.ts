import { useCallback, useEffect, useEffectEvent, useRef, useState } from 'react'
import { ApiError, getDetail } from './api'
import { hydrate, newer, receive, savedOnly, type Feed } from './feed'

/** Tag results by the requested route so even the render before effect cleanup
 * cannot display the previous conversation or acknowledge its read marker. */
type View = {
  id: string
  branchId?: string
  feed?: Feed
  error: string
  reconnecting: boolean
}

const interval = 5000

/** Follow one tab's conversation using only GET requests. A fresh snapshot
 * authorizes and supplies each attachment. Only explicit user actions write. */
export function useConversation(id: string | undefined, branchId: string | undefined,
  onRefreshList: () => void, onUnauthorized: () => void) {
  const [view, setView] = useState<View>()
  const refreshList = useEffectEvent(onRefreshList)
  const unauthorized = useEffectEvent(onUnauthorized)
  const reload = useRef<() => void>(undefined)
  const refresh = useCallback(() => reload.current?.(), [])

  useEffect(() => {
    setView(undefined)
    if (!id) return
    const conversation = id
    let feed: Feed | undefined
    let source: EventSource | undefined
    let request: AbortController | undefined
    let again = false
    let timer: number | undefined
    let delay = interval
    let retryAt = 0
    let resetAt = -Infinity
    let stopped = false

    /** Publish a coherent cursor and draft together. */
    function show(error = '', reconnecting = false) {
      setView({ id: conversation, branchId, feed, error, reconnecting })
    }

    /** Detaching never withdraws a prompt or stops the worker. */
    function detach() {
      source?.close()
      source = undefined
    }

    /** Keep a single wake-up even if a connection fails during a GET. */
    function schedule(wait: number) {
      window.clearTimeout(timer)
      timer = window.setTimeout(load, wait)
    }

    /** EventSource hides HTTP status and Retry-After. Respect the capacity
     * response's minimum delay, even if another action refreshes the detail. */
    function backoff() {
      retryAt = Date.now() + delay
      delay = Math.min(30_000, delay * 2)
      schedule(retryAt - Date.now())
    }

    /** A transport reset or unmatched suffix invalidates both preview and
     * cursor. A GET begun before the gap cannot supply a reliable repair. */
    function reset() {
      detach()
      request?.abort()
      request = undefined
      if (feed) feed = { ...feed, detail: savedOnly(feed.detail) }
      show('', true)
      // Repair the first gap immediately, but never loop on a bad baseline.
      if (Date.now() - resetAt < interval) return backoff()
      resetAt = Date.now()
      void load()
    }

    /** Keep the stream across routine polls. A GET can overtake delivery,
     * so receive discards any frames already included in its snapshot. */
    function attach(after: string) {
      const events = new EventSource('/api/conversations/' + encodeURIComponent(conversation) +
        '/events?after=' + encodeURIComponent(after))
      let lastHint: string | undefined
      source = events
      events.onopen = () => {
        if (source !== events) return
        delay = interval
        show()
      }
      events.onerror = () => {
        if (source !== events) return
        detach()
        show('', true)
        backoff()
      }
      events.addEventListener('reset', () => {
        if (source === events) reset()
      })
      /** Lifecycle events reload committed state. Text frames update only
       * this tab's preview and never touch SQL or the sidebar. */
      function update(message: MessageEvent<string>) {
        if (source !== events || !feed) return
        let next
        try {
          next = receive(feed, message)
        } catch {
          return reset()
        }
        if (next === 'reset') return reset()
        if (next === 'refresh') {
          // Ignore a repeated hint while the GET is still in progress.
          if (message.lastEventId === lastHint) return
          lastHint = message.lastEventId
          return void load()
        }
        if (next === feed) return
        feed = next
        show()
      }
      events.addEventListener('agui', update)
      events.addEventListener('chatz', update)
    }

    /** Serialize reads and coalesce bursts of lifecycle hints. A second
     * pass picks up a commit made while the first snapshot was in flight. */
    async function load() {
      if (stopped) return
      if (request) {
        again = true
        return
      }
      window.clearTimeout(timer)
      again = false
      request = new AbortController()
      const { signal } = request
      try {
        const snapshot = await getDetail(conversation, branchId, signal)
        if (signal.aborted) return
        if (snapshot.conversation.id !== conversation || (branchId && snapshot.branchId !== branchId)) {
          throw new ApiError(404, 'conversation_not_found')
        }
        const detail = hydrate(snapshot)
        const previous = feed?.detail
        const cursor = detail.streamCursor
        // If a stream moved past the incoming snapshot, reattach from the
        // snapshot's own baseline so the intervening suffix is replayed.
        if (!cursor || (previous?.streamCursor && newer(previous.streamCursor, cursor))) detach()
        feed = { ...feed, detail }
        if (previous && (previous.through !== detail.through ||
          previous.conversation.status !== detail.conversation.status)) refreshList()

        const busy = ['queued', 'running', 'stopping', 'waiting'].includes(detail.conversation.status)
        if (detail.conversation.archivedAt) return show()
        if (!cursor || typeof EventSource === 'undefined') {
          show('', busy)
          backoff()
        } else if (retryAt > Date.now()) {
          show('', true)
          schedule(retryAt - Date.now())
        } else {
          if (!source) attach(cursor)
          show()
          // Poll only while work is outstanding. This catches lost terminal
          // events without repeatedly fetching a quiet saved transcript.
          if (busy) schedule(interval)
        }
      } catch (error) {
        if (signal.aborted) return
        if (error instanceof ApiError && error.status < 500) {
          again = false
          window.clearTimeout(timer)
          detach()
          feed = undefined
          show('This conversation is unavailable.')
          if (error.status === 401 || error.status === 403) unauthorized()
        } else {
          show('Couldn’t refresh the conversation. Trying again…', true)
          backoff()
        }
      } finally {
        if (!signal.aborted) {
          request = undefined
          if (again) void load()
        }
      }
    }

    reload.current = load
    window.addEventListener('focus', load)
    // Skip Strict Mode's immediately disposed first mount.
    queueMicrotask(load)
    return () => {
      stopped = true
      reload.current = undefined
      window.removeEventListener('focus', load)
      window.clearTimeout(timer)
      request?.abort()
      detach()
    }
  }, [id, branchId])

  const current = view && view.id === id && view.branchId === branchId ? view : undefined
  const feed = current?.feed
  const turn = feed?.detail.turn
  return {
    detail: feed?.detail,
    error: current?.error ?? '',
    reconnecting: current?.reconnecting ?? false,
    contextOmitted: !!turn && feed?.omittedTurn === turn.id,
    liveStatus: turn?.state === 'running' && feed?.status?.turnId === turn.id ? feed.status.value : undefined,
    refresh,
  }
}
