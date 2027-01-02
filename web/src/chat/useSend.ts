import { useEffect, useLayoutEffect, useRef, useState, type RefObject } from 'react'
import { useLocation, useNavigate } from 'react-router'
import { ApiError, createChat, newKey, sendMessage, type SendInput } from './api'
import type { Detail } from './types'

/** A local echo belongs to one explicit send. It can outlive an ambiguous
 * HTTP error until a receipt, queued input or saved message confirms it. */
export type Outgoing = {
  key: string
  creationKey: string
  text: string
  clientMessageId: string
  target?: { id: string, body: SendInput }
  messageId?: string
  error?: string
  editable?: boolean
}

/** Only the current owner's unsent text and delivery receipt survive the
 * visibility lock. The transcript and stream position must load afresh. */
export type Composition = { text: string, echo?: Outgoing }

/** Freeze the observed head and turn with the request, including null on a new branch. */
function targetFor(detail: Detail, text: string, clientMessageId: string) {
  const branch = detail.branches.find(item => item.id === detail.branchId)!
  const turn = detail.turn
  const body: SendInput = { text, clientMessageId, branchId: branch.id, expectedHeadId: branch.headMessageId }
  if (turn?.state === 'running' && turn.branchId === branch.id) body.turnId = turn.id
  return { id: detail.conversation.id, body }
}

/** Readbacks can arrive before the HTTP response. Reconcile by either ID,
 * never by text, since identical prompts can be sent intentionally. */
export function confirmed(detail: Detail | undefined, echo: Outgoing) {
  return detail?.messages.some(m => m.id === echo.messageId || m.clientMessageId === echo.clientMessageId) ||
    detail?.queuedInputs.some(q => q.messageId === echo.messageId || q.clientMessageId === echo.clientMessageId)
}

/** Only onNew and Retry send may write. Navigation drops the local request
 * without withdrawing a command that has already reached the server. */
export function useSend(detail: Detail | undefined, csrf: string, refresh: () => void,
  refreshList: () => void, onUnauthorized: () => void, composition: RefObject<Composition | null>) {
  const navigate = useNavigate()
  const { key } = useLocation()
  const [pending, setPending] = useState<Outgoing | undefined>(() => composition.current?.echo)
  const [sending, setSending] = useState(false)
  const flight = useRef<AbortController | null>(null)
  useEffect(() => () => flight.current?.abort(), [])

  const echo = pending && !confirmed(detail, pending) ? pending : undefined
  useLayoutEffect(() => {
    // Closing the tab's view can interrupt either POST. Preserve both keys
    // and require an explicit retry if the next snapshot cannot confirm it.
    const saved = echo && !echo.messageId && !echo.error
      ? { ...echo, error: 'Couldn’t confirm delivery. Retry with the same message.' } : echo
    composition.current = { text: composition.current?.text ?? '', echo: saved }
  }, [composition, echo])
  useEffect(() => {
    if (pending && !echo) setPending(undefined)
  }, [pending, echo])

  /** Retain a successful creation even if the subsequent send is interrupted. */
  async function submit(input: Outgoing) {
    if (flight.current) return
    const request = new AbortController()
    flight.current = request
    setSending(true)
    let attempt = { ...input, error: undefined }
    setPending(attempt)
    try {
      if (!attempt.target) {
        const chat = await createChat(csrf, input.creationKey, request.signal)
        if (request.signal.aborted) return
        attempt = { ...attempt, target: { id: chat.conversationId, body: {
          branchId: chat.branchId, expectedHeadId: null, text: input.text, clientMessageId: input.clientMessageId,
        } } }
      }
      const target = attempt.target!
      const receipt = await sendMessage(target.id, csrf, input.key, target.body, request.signal)
      if (request.signal.aborted) return
      setPending({ ...attempt, messageId: receipt.messageId })
      refreshList()
      if (detail) refresh()
      else {
        // A follow-up may already be in the editor. Carry only the router's
        // opaque key in history, keeping text and retry credentials in memory.
        navigate('/chat/' + target.id, { replace: true, state: { compositionKey: key } })
      }
    } catch (err) {
      if (request.signal.aborted) return
      const status = err instanceof ApiError ? err.status : 0
      if (status === 401 || status === 403) onUnauthorized()
      // A conflict needs a new, user-reviewed request against fresh history.
      // A timeout may have succeeded, so never retry it with a new key.
      const error = status === 409 ? 'This chat changed. Review your message before sending again.'
        : status === 422 ? 'Check your message. It must contain text and fit in 64 KiB.'
        : status === 404 ? 'This chat is no longer available.'
        : 'Couldn’t confirm delivery. Retry with the same message.'
      setPending({ ...attempt, error, editable: [409, 422, 404].includes(status) })
      if (detail) refresh()
    } finally {
      flight.current = null
      if (!request.signal.aborted) setSending(false)
    }
  }

  /** Allocate the client IDs exactly once, at the user's send action. */
  async function send(text: string) {
    if (echo || sending || !text.trim()) return
    const clientMessageId = newKey()
    const input = {
      key: newKey(), creationKey: newKey(), clientMessageId, text,
      target: detail && targetFor(detail, text, clientMessageId),
    }
    if (new TextEncoder().encode(text).length > 65536) {
      setPending({ ...input, error: 'This message exceeds 64 KiB. Shorten it and try again.', editable: true })
      return
    }
    await submit(input)
  }

  // An SSE hint may reconcile the echo before its POST finishes. Keep the
  // second prompt in the composer until the first HTTP request settles.
  return { echo, sending, send, retry: () => echo && submit(echo), dismiss: () => setPending(undefined) }
}
