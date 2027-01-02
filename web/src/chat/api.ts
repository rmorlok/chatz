import type { Detail, Summary } from './types'

const root = '/api/conversations'

/** Only typed error codes and HTTP status cross the API boundary. */
export class ApiError extends Error {
  constructor(readonly status: number, readonly code: string) {
    super(code)
  }
}

/** A send retry must retain the original input, even if a later read changed the head. */
export type SendInput = {
  branchId: string
  expectedHeadId: string | null
  clientMessageId: string
  text: string
  turnId?: string
}

/** A fresh correlation key per explicit action, also usable on HTTP development origins. */
export function newKey() {
  return crypto.getRandomValues(new Uint32Array(4)).join('-')
}

/** Send only to Chatz. WebKit needs strict-origin to send Origin under the page's no-referrer policy. */
async function request<T>(path: string, signal: AbortSignal, write?: {
  method: 'POST' | 'PATCH', csrf: string, body: object, key?: string
}): Promise<T> {
  const response = await fetch(root + path, {
    mode: 'same-origin', credentials: 'same-origin', redirect: 'error', cache: 'no-store',
    signal: AbortSignal.any([signal, AbortSignal.timeout(15000)]),
    ...(write && {
      method: write.method, referrerPolicy: 'strict-origin',
      headers: {
        'Content-Type': 'application/json', 'X-CSRF-Token': write.csrf,
        ...(write.key && { 'Idempotency-Key': write.key }),
      },
      body: JSON.stringify(write.body),
    }),
  })
  if (!response.ok) {
    const problem = await response.json().catch(() => null)
    throw new ApiError(response.status, problem?.error ?? 'unavailable')
  }
  if (response.status === 204) return undefined as T
  return response.json()
}

/** Read a page of activity, keeping the opaque cursor scoped to its archive filter. */
export function getPage(archived: boolean, after: string | null, signal: AbortSignal) {
  const params = new URLSearchParams({ limit: '30' })
  if (archived) params.set('archived', 'true')
  if (after) params.set('after', after)
  return request<{ conversations: Summary[], nextCursor: string | null }>('?' + params, signal)
}

/** Read the requested branch without changing another tab's selection. */
export function getDetail(id: string, branchId: string | undefined, signal: AbortSignal) {
  const query = branchId ? '?branch=' + encodeURIComponent(branchId) : ''
  return request<Detail>('/' + encodeURIComponent(id) + query, signal)
}

/** Create on the first send so visits to the empty workspace do not leave blank chats. */
export function createChat(csrf: string, key: string, signal: AbortSignal) {
  return request<{ conversationId: string, branchId: string }>('', signal, {
    method: 'POST', csrf, key, body: {},
  })
}

/** Queue one prompt. The server owns promotion into the transcript. */
export function sendMessage(id: string, csrf: string, key: string, body: SendInput, signal: AbortSignal) {
  return request<{ messageId: string }>('/' + encodeURIComponent(id) + '/messages', signal, {
    method: 'POST', csrf, key, body,
  })
}

/** The server recovers the original input and chooses the destination branch.
 * A repeated request with the same key returns the same turn and branch. */
export function retryTurn(id: string, turnId: string, csrf: string, key: string, signal: AbortSignal) {
  const path = '/' + encodeURIComponent(id) + '/turns/' + encodeURIComponent(turnId) + '/retry'
  return request<{ turnId: string, branchId: string }>(path, signal, {
    method: 'POST', csrf, key, body: {},
  })
}

/** Protect a newer title from an edit begun on an older version. */
export function renameChat(chat: Summary, title: string, csrf: string, signal: AbortSignal) {
  return request<void>('/' + encodeURIComponent(chat.id), signal, {
    method: 'PATCH', csrf, body: { revision: chat.revision, title },
  })
}

/** Acknowledge only the saved version that was visible in the selected branch. */
export function markSeen(detail: Detail, csrf: string, signal: AbortSignal) {
  return request<{seenThrough: string}>('/' + encodeURIComponent(detail.conversation.id) + '/seen', signal, {
    method: 'POST', csrf, body: { branchId: detail.branchId, through: detail.through },
  })
}
