import { once } from 'node:events'
import { createServer, type ServerResponse } from 'node:http'
import type { Detail, Summary } from '../src/chat/types'

// Match the identifiers and text of the published AG-UI success fixture.
const conversationId = 'cnv_7Ks9mPqR2xvN3bXY'
const branchId = 'brn_Q5mW3pR8tH2zN6kL'
const turnId = 'trn_x7Cq5Gm2L9paB4Vr'
const promptId = 'msg_7Ks9mPqR2xvN3bXY'
const now = '2026-12-01T13:00:00Z'

/** A turn with a partial answer and a later status hint. The three cursors differ. */
export function runningDetail(): Detail {
  const through = '9007199254740993'
  return {
    conversation: {
      id: conversationId, title: 'Planning our next meeting', titleSource: 'prompt', status: 'running',
      revision: '1', lastActivityAt: now, archivedAt: null, lastBranchId: branchId,
      lastActiveBranchId: branchId, unread: false, unreadBranchId: null,
    },
    branchId, through, streamCursor: '103-0',
    branches: [{ id: branchId, headMessageId: promptId, revision: '1', lastEventSeq: through, seenThrough: through }],
    messages: [{
      id: promptId, clientMessageId: 'first', originBranchId: branchId, turnId, parentId: null,
      role: 'user', content: 'When should we meet?', disposition: 'complete', createdAt: now,
    }],
    queuedInputs: [],
    turn: { id: turnId, branchId, inputHeadId: promptId, state: 'running', startedAt: now, endedAt: null },
    draft: {
      branchId, turnId, parentId: promptId, messageId: 'msg_Zp72M4skWq8v3TNf',
      generationId: 'rsp_6bFxYQ8v3PLd0cTm', text: 'Meet on ', streamCursor: '102-0',
    },
  }
}

/** A saved assistant prefix survives interruption and must remain on its original path. */
export function failedDetail(): Detail {
  const detail = runningDetail()
  const draft = detail.draft!
  detail.messages.push({
    ...detail.messages[0]!, id: draft.messageId, role: 'assistant', clientMessageId: null,
    parentId: draft.parentId, content: 'Friday is a good option. I would suggest', disposition: 'failed',
  })
  detail.branches[0]!.headMessageId = draft.messageId
  detail.turn!.state = detail.conversation.status = 'interrupted'
  detail.turn!.endedAt = now
  detail.draft = undefined
  return detail
}

/** Serve the signed-in browser through Vite's real HTTP proxy. Tests control the
 * saved snapshot and SSE updates separately to simulate lost delivery. */
export async function startChat() {
  const streams = new Set<ServerResponse>()
  const chat = {
    detail: runningDetail(),
    others: [] as Summary[],
    nextCursor: null as string | null,
    attachments: [] as string[],
    /** Count live readers to verify navigation detaches a quiet tab. */
    get viewers() { return streams.size },
    writes: [] as string[],
    /** Deliver the same named event to each attached tab, ending stale streams on reset. */
    send(id: string, frame: { event: string; data: unknown }) {
      for (const stream of streams) {
        stream.write(`id: ${id}\nevent: ${frame.event}\ndata: ${JSON.stringify(frame.data)}\n\n`)
        if (frame.event === 'reset') stream.end()
      }
    },
    /** Close active SSE connections as well as the listener before the next test. */
    async close() {
      const done = once(server, 'close')
      server.close()
      server.closeAllConnections()
      await done
    },
  }
  const server = createServer((req, res) => {
    const { pathname, searchParams } = new URL(req.url!, 'http://localhost')
    res.setHeader('Cache-Control', 'no-store')
    res.setHeader('Content-Type', 'application/json')
    if (pathname === '/auth/login') {
      return res.end(JSON.stringify({ csrfToken: 'authenticated', userId: 'usr_K9mZ3pQ7bR5xV2nL' }))
    }
    if (pathname === '/auth/activity') return res.writeHead(204).end()

    // Keep conversation writes observable even if an unexpected retry fails.
    const path = '/api/conversations/' + chat.detail.conversation.id
    if (req.method !== 'GET') {
      chat.writes.push(pathname)
      if (req.headers['x-csrf-token'] !== 'authenticated') return res.writeHead(403).end()
      if (pathname === path + '/seen') return res.end(JSON.stringify({ seenThrough: chat.detail.through }))
      if (pathname === '/api/conversations') return res.writeHead(201).end(JSON.stringify({ conversationId, branchId }))
    } else if (pathname === '/api/conversations') {
      return res.end(JSON.stringify({ conversations: [chat.detail.conversation, ...chat.others], nextCursor: chat.nextCursor }))
    } else if (pathname === path) {
      return res.end(JSON.stringify(chat.detail))
    } else if (pathname === path + '/events') {
      chat.attachments.push(searchParams.get('after') ?? '')
      streams.add(res)
      res.on('close', () => streams.delete(res))
      res.writeHead(200, { 'Content-Type': 'text/event-stream' })
      res.write('retry: 5000\n\n')
      return
    }
    res.writeHead(404).end(JSON.stringify({ error: 'conversation_not_found' }))
  })
  server.listen(19090, '127.0.0.1')
  await once(server, 'listening')
  return chat
}
