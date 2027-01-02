/** A sidebar row. Saved activity, unread work and the default URL can each point to different branches. */
export type Summary = {
  id: string
  title: string
  titleSource: string
  lastActivityAt: string
  archivedAt: string | null
  revision: string
  lastBranchId: string
  lastActiveBranchId: string | null
  status: string
  unread: boolean
  unreadBranchId: string | null
}

/** Saved versions stay decimal strings, including values above Number.MAX_SAFE_INTEGER. */
export type Branch = {
  id: string
  headMessageId: string | null
  revision: string
  lastEventSeq: string
  seenThrough: string
}

/** An immutable transcript entry. A promoted prompt keeps its client correlation ID. */
export type Message = {
  id: string
  originBranchId: string
  parentId: string | null
  turnId: string | null
  clientMessageId: string | null
  role: 'user' | 'assistant'
  content: string
  disposition: string
  createdAt: string
}

/** A saved prompt still waiting for admission to the transcript. */
export type QueuedInput = {
  commandId: string
  commandSeq: string
  messageId: string
  clientMessageId: string
  branchId: string
  targetTurnId: string | null
  content: string
  createdAt: string
}

/** The selected branch's active turn or most recent outcome. */
export type Turn = {
  id: string
  branchId: string
  inputHeadId: string | null
  state: string
  reason?: string
  startedAt: string
  endedAt: string | null
}

/** Provisional text is only meaningful with its generation, parent and cursor. */
export type Draft = {
  branchId: string
  turnId: string
  parentId: string
  messageId: string
  generationId: string
  text: string
  streamCursor: string
}

/** One saved view, optionally accompanied by a matching Redis preview. */
export type Detail = {
  conversation: Summary
  branchId: string
  branches: Branch[]
  messages: Message[]
  queuedInputs: QueuedInput[]
  retryQueued?: boolean // An explicit Retry on this branch is awaiting admission.
  turn: Turn | null
  through: string
  draft?: Draft
  streamCursor?: string
}
