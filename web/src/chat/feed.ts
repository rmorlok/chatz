import type { Detail } from './types'

/** A tab owns one snapshot and its stream position. Hints can arrive while the
 * admission GET is still in flight, so only show them for the matching turn. */
export type Feed = {
  detail: Detail
  omittedTurn?: string
  status?: { turnId: string; value: 'working' | 'waiting' | 'stopping' }
}

/** Compare both unsigned Redis ID components without losing precision. IDs can
 * skip numbers. Only the server can detect a missing predecessor. */
export function newer(a: string, b: string) {
  const [ms, seq] = a.split('-')
  const [time, index] = b.split('-')
  return ms === time ? BigInt(seq!) > BigInt(index!) : BigInt(ms!) > BigInt(time!)
}

/** Restrict resume IDs to explicit Redis stream positions. */
function cursor(value?: string): value is string {
  return !!value && /^\d{1,20}-\d{1,20}$/.test(value)
}

/** A draft is only meaningful while the saved input is still the branch head. */
function inputHead({ branches, branchId, turn }: Detail) {
  if (turn?.state !== 'running' || turn.branchId !== branchId) return
  const head = branches.find((branch) => branch.id === branchId)?.headMessageId
  if (head && head === turn.inputHeadId) return head
}

/** Never keep a cursor whose prefix was discarded. This also covers a saved
 * message that won the race with the independent Redis snapshot. */
export function savedOnly(detail: Detail): Detail {
  return { ...detail, draft: undefined, streamCursor: undefined }
}

/** Verify the draft and cursor together before allowing an SSE attachment. */
export function hydrate(detail: Detail): Detail {
  const { draft, streamCursor } = detail
  if (detail.conversation.archivedAt || !cursor(streamCursor)) return savedOnly(detail)
  if (!draft) return detail
  if (draft.branchId !== detail.branchId || draft.turnId !== detail.turn?.id || typeof draft.text !== 'string' ||
    draft.parentId !== inputHead(detail) || !draft.messageId || !draft.generationId ||
    !cursor(draft.streamCursor) || newer(draft.streamCursor, streamCursor) ||
    detail.messages.some((message) => message.id === draft.messageId)) return savedOnly(detail)
  return detail
}

/** Apply a frame atomically to its cursor and text. Lifecycle events request a
 * saved refresh. A gap requires discarding the entire provisional baseline. */
export function receive(feed: Feed, { lastEventId, data }: MessageEvent<string>): Feed | 'refresh' | 'reset' {
  const { detail } = feed
  if (!cursor(lastEventId) || !detail.streamCursor) return 'reset'
  const frame = JSON.parse(data)
  if (frame?.v !== 1 || !frame.event || !frame.branchId) return 'reset'
  const { branchId, turnId, generationId, event } = frame
  const { type, messageId } = event
  // A saved refresh can jump past a notice that's still in the browser's
  // event queue. This idempotent hint isn't part of the saved transcript.
  if (branchId === detail.branchId && type === 'TURN_STATUS' && event.status === 'context_omitted' &&
    turnId && turnId !== feed.omittedTurn) feed = { ...feed, omittedTurn: turnId }
  if (!newer(lastEventId, detail.streamCursor)) return feed
  const next = { ...feed, detail: { ...detail, streamCursor: lastEventId } }
  // A conversation stream is shared by all its branches. Never splice a
  // different branch's text or status into this tab's selected history.
  if (branchId !== detail.branchId) {
    return ['RUN_FINISHED', 'RUN_ERROR', 'REFRESH'].includes(type) ? 'refresh' : next
  }

  switch (type) {
    case 'TURN_STATUS':
      if (['working', 'waiting', 'stopping'].includes(event.status)) {
        return { ...next, status: { turnId, value: event.status } }
      }
      return next
    case 'TEXT_MESSAGE_START':
    case 'TEXT_RESET':
    case 'TEXT_MESSAGE_CONTENT': {
      const draft = detail.draft
      const parentId = inputHead(detail)
      if (!parentId || turnId !== detail.turn?.id || typeof messageId !== 'string' || !messageId ||
        typeof generationId !== 'string' || !generationId) return 'reset'
      // Validate ancestry when opening the span. Deltas only need to match
      // the already validated span, independent of saved transcript length.
      let text = ''
      if (type === 'TEXT_MESSAGE_CONTENT') {
        if (!draft || draft.messageId !== messageId || draft.generationId !== generationId ||
          typeof event.delta !== 'string') return 'reset'
        text = draft.text + event.delta
      } else {
        if (detail.messages.some((message) => message.id === messageId)) return 'reset'
        if (type === 'TEXT_RESET') text = event.text ?? ''
        if (typeof text !== 'string') return 'reset'
      }
      next.detail.draft = { branchId, turnId, parentId, messageId, generationId, text, streamCursor: lastEventId }
      return next
    }
    case 'TEXT_MESSAGE_END':
    case 'REFRESH':
      // A late cleanup from a prior attempt cannot clear its replacement.
      if (generationId && detail.draft && generationId !== detail.draft.generationId) return next
      return 'refresh'
    case 'INPUT_QUEUED':
    case 'INPUT_PROMOTED':
    case 'RUN_STARTED':
    case 'RUN_FINISHED':
    case 'RUN_ERROR':
      return 'refresh'
    default:
      return 'reset'
  }
}
