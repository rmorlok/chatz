import { useCallback, useEffect, useEffectEvent, useRef, useState } from 'react'
import { Link, useMatch } from 'react-router'
import { Clock3, LoaderCircle } from 'lucide-react'
import { ApiError, getPage } from './api'
import type { Summary } from './types'

/** Track the loaded prefix of an activity-ordered list. A newly active chat can
 * move ahead of an old page boundary, so refresh that prefix with fresh cursors. */
export function useHistory(archived: boolean, onUnauthorized: () => void) {
  const [items, setItems] = useState<Summary[]>([])
  const [error, setError] = useState(false)
  const [more, setMore] = useState(false)
  const [loading, setLoading] = useState(true)
  const pages = useRef(1)
  const next = useRef<string | null>(null)
  const current = useRef<AbortController | null>(null)
  const unauthorized = useEffectEvent(onUnauthorized)

  /** A refresh supersedes stale requests. Retry a failed page from the same cursor. */
  const load = useCallback(async (append = false) => {
    current.current?.abort()
    const controller = new AbortController()
    current.current = controller
    const { signal } = controller
    if (append) setLoading(true)
    try {
      const rows: Summary[] = []
      let cursor = append ? next.current : null
      let count = 0
      do {
        const page = await getPage(archived, cursor, signal)
        if (signal.aborted) return
        rows.push(...page.conversations)
        cursor = page.nextCursor
        count++
      } while (!append && cursor && count < pages.current)
      pages.current = append ? pages.current + 1 : count
      next.current = cursor
      setItems(previous => {
        const all = append ? previous.concat(rows) : rows
        return [...new Map(all.map(row => [row.id, row])).values()]
      })
      setMore(!!cursor)
      setError(false)
    } catch (err) {
      if (signal.aborted) return
      if (err instanceof ApiError && [401, 403].includes(err.status)) unauthorized()
      setError(true)
    } finally {
      if (!signal.aborted) setLoading(false)
    }
  }, [archived])
  const refresh = useCallback(() => { void load() }, [load])

  useEffect(() => {
    let active = true
    queueMicrotask(() => { if (active) refresh() })
    window.addEventListener('focus', refresh)
    return () => {
      active = false
      current.current?.abort()
      window.removeEventListener('focus', refresh)
    }
  }, [refresh])

  // Other conversations have no SSE listener in this tab. Poll while any
  // visible row still needs a result, including a message queued offline.
  const waiting = items.some(row => ['queued', 'running', 'stopping', 'waiting'].includes(row.status))
  useEffect(() => {
    if (!waiting && !error) return
    const timer = window.setInterval(() => {
      if (!document.hidden && !loading) refresh()
    }, error ? 15000 : 5000)
    return () => window.clearInterval(timer)
  }, [waiting, error, loading, refresh])

  return { items, loading, error, more, refresh, loadMore: () => load(true) }
}

/** Open unread work first. Once caught up, resume the most recently active branch. */
export function History({ history, archived = false }: {
  history: ReturnType<typeof useHistory>, archived?: boolean
}) {
  const selected = useMatch('/chat/:conversationId')?.params.conversationId
  return <div className="history">
    {history.items.map(row => {
      const working = ['running', 'stopping'].includes(row.status)
      const waiting = ['queued', 'waiting'].includes(row.status)
      const status = working ? 'Working' : waiting ? 'Waiting' : row.unread ? 'Unread' : ''
      // Keep the plain URL when it already opens the latest branch. A
      // retry fork needs an explicit link even after its answer was read.
      const resume = row.lastActiveBranchId === row.lastBranchId ? null : row.lastActiveBranchId
      const target = row.unreadBranchId ?? resume
      const branch = target ? '?branch=' + encodeURIComponent(target) : ''
      return <Link key={row.id} to={'/chat/' + row.id + branch} className="history-row"
        aria-current={selected === row.id ? 'page' : undefined} title={row.title || 'New chat'}>
        <span className="history-title">{row.title || 'New chat'}</span>
        {status && <span className="history-state" title={status} aria-label={status} role="img">
          {working ? <LoaderCircle className="spin" size={15} /> :
            waiting ? <Clock3 size={15} /> : <span className="unread-dot" />}
        </span>}
      </Link>
    })}
    {!history.items.length && !history.error && <p className="history-hint">
      {history.loading ? 'Loading chats…' : archived ? 'No archived chats yet.' : 'Your chats will appear here.'}
    </p>}
    {history.error && <button className="subtle" onClick={history.refresh}>Reload chats</button>}
    {history.more && <button className="subtle" disabled={history.loading} onClick={history.loadMore}>
      {history.loading ? 'Loading…' : 'Load more'}
    </button>}
  </div>
}
