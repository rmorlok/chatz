import { act, cleanup, renderHook } from '@testing-library/react'
import { afterEach, expect, test, vi } from 'vitest'
import { runningDetail } from '../../tests/chat-fixture'
import * as api from './api'
import type { Detail } from './types'
import { useConversation } from './useConversation'

/** Expose a tab's EventSource lifecycle without opening a network socket. */
class Stream extends EventTarget {
  static opened: Stream[] = []
  onerror?: () => void
  close = vi.fn()

  /** Remember the attachment URL so the test can inspect the resume cursor. */
  constructor(readonly url: string) {
    super()
    Stream.opened.push(this)
  }
}

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  Stream.opened = []
})

/** Start with an empty branch before the first prompt arrives. */
function idleDetail(): Detail {
  const detail = runningDetail()
  detail.conversation.status = 'idle'
  detail.branches[0]!.headMessageId = null
  return { ...detail, messages: [], turn: null, draft: undefined, streamCursor: '0-0' }
}

/** Model a terminal snapshot with no preview, preserving the transport state. */
function completed(detail: Detail): Detail {
  return {
    ...detail, draft: undefined, turn: { ...detail.turn!, state: 'complete' },
    conversation: { ...detail.conversation, status: 'complete' },
  }
}

/** Mount a viewer whose snapshot and connection clock are test-controlled. */
async function open(initial = runningDetail()) {
  vi.useFakeTimers()
  vi.stubGlobal('EventSource', Stream)
  const read = vi.spyOn(api, 'getDetail').mockResolvedValue(initial)
  const refreshList = vi.fn()
  const unauthorized = vi.fn()
  const hook = renderHook((id?: string) => useConversation(id, undefined, refreshList, unauthorized),
    { initialProps: initial.conversation.id })
  await act(async () => {})
  return { ...hook, initial, read, refreshList, unauthorized, first: Stream.opened[0]! }
}

test('two quick turns keep streaming when their first deltas overtake the run snapshot', async () => {
  const { first, read, result } = await open(idleDetail())
  for (const n of [1, 2]) {
    // The first snapshot predates all text. The second already includes the first delta.
    const running = runningDetail()
    const turnId = `trn_${n}`
    const generationId = `rsp_${n}`
    const messageId = `msg_answer_${n}`
    running.turn!.id = turnId
    running.messages[0]!.turnId = turnId
    running.streamCursor = n === 1 ? '1-0' : '2-2'
    running.draft = n === 1 ? undefined : {
      ...running.draft!, turnId, generationId, messageId, streamCursor: running.streamCursor,
    }
    read.mockImplementationOnce(() => new Promise(resolve => setTimeout(() => resolve(running), 150)))

    /** Deliver ordered frames on the same conversation stream for both turns. */
    function send(index: number, type: string, delta?: string) {
      const { branchId } = running
      const data = type.startsWith('RUN_')
        ? { v: 1, branchId, turnId, event: { type, runId: turnId, threadId: branchId } }
        : { v: 1, branchId, turnId, generationId, event: { type, messageId, delta } }
      first.dispatchEvent(new MessageEvent('agui', { lastEventId: `${n}-${index}`, data: JSON.stringify(data) }))
    }

    // Text arrives 40 ms into the 150 ms read, before the viewer knows this turn.
    act(() => send(0, 'RUN_STARTED'))
    await act(() => vi.advanceTimersByTimeAsync(40))
    act(() => {
      send(1, 'TEXT_MESSAGE_START')
      send(2, 'TEXT_MESSAGE_CONTENT', 'Meet on ')
      send(3, 'TEXT_MESSAGE_CONTENT', 'Friday')
    })
    expect(first.close).not.toHaveBeenCalled()
    expect(result.current.detail?.draft).toBeUndefined()

    // Apply just the missing suffix, then continue with the very next live delta.
    await act(() => vi.advanceTimersByTimeAsync(110))
    expect(result.current.detail?.draft).toMatchObject({ turnId, text: 'Meet on Friday', streamCursor: `${n}-3` })
    act(() => send(4, 'TEXT_MESSAGE_CONTENT', '!'))
    expect(result.current.detail?.draft?.text).toBe('Meet on Friday!')
    expect(result.current.reconnecting).toBe(false)
    expect(Stream.opened).toHaveLength(1)

    // Finish and start the next turn inside the five-second gap retry window.
    read.mockResolvedValue({ ...completed(running), streamCursor: `${n}-5` })
    await act(async () => send(5, 'RUN_FINISHED'))
    expect(result.current.detail?.turn?.state).toBe('complete')
    await act(() => vi.advanceTimersByTimeAsync(3000))
  }
})

test('a busy chat without Redis polls every five seconds even after a long idle backoff', async () => {
  const { read, result } = await open({ ...idleDetail(), streamCursor: undefined })
  // A successful send refreshes the idle chat while Redis is still unavailable.
  await act(() => vi.advanceTimersByTimeAsync(40_000))
  const running = { ...runningDetail(), draft: undefined, streamCursor: undefined }
  read.mockResolvedValue(running)
  await act(async () => result.current.refresh())
  expect(result.current.detail?.turn?.state).toBe('running')

  // Stay busy through one poll, then observe the saved outcome on the next.
  read.mockClear()
  await act(() => vi.advanceTimersByTimeAsync(5000))
  expect(read).toHaveBeenCalledOnce()
  const saved = completed(running)
  const prompt = running.messages[0]!
  saved.messages = [prompt, { ...prompt, id: 'msg_answer', role: 'assistant', clientMessageId: null,
    parentId: prompt.id, content: 'Meet on Friday!' }]
  saved.branches = [{ ...running.branches[0]!, headMessageId: 'msg_answer' }]
  read.mockResolvedValue(saved)
  await act(() => vi.advanceTimersByTimeAsync(5000))
  expect(result.current.detail?.turn?.state).toBe('complete')
  expect(result.current.detail?.messages.at(-1)?.content).toBe('Meet on Friday!')
  expect(Stream.opened).toHaveLength(0)

  // A restored cursor permits attachment immediately, even after the long idle period.
  read.mockResolvedValue({ ...saved, streamCursor: '105-0' })
  await act(async () => result.current.refresh())
  expect(Stream.opened[0]?.url).toMatch(/events\?after=105-0$/)
})

test('polls during work, stops on a missed completion and rechecks authorization on focus', async () => {
  const { initial, first, read, refreshList, unauthorized, result } = await open()
  expect(first.url).toMatch(/events\?after=103-0$/)

  // The worker settled but the terminal frame disappeared.
  read.mockResolvedValue(completed(initial))
  await act(() => vi.advanceTimersByTimeAsync(5000))
  expect(result.current.detail?.turn?.state).toBe('complete')
  expect(refreshList).toHaveBeenCalledOnce()
  await act(() => vi.advanceTimersByTimeAsync(60_000))
  expect(read).toHaveBeenCalledTimes(2)

  // A new authorization failure clears private text before handing off.
  read.mockRejectedValue(new api.ApiError(401, 'unauthorized'))
  await act(async () => { window.dispatchEvent(new Event('focus')) })
  expect(result.current.detail).toBeUndefined()
  expect(first.close).toHaveBeenCalledOnce()
  expect(unauthorized).toHaveBeenCalledOnce()
  await act(() => vi.advanceTimersByTimeAsync(60_000))
  expect(read).toHaveBeenCalledTimes(3)
})

test('a repeated reset cannot trigger an immediate snapshot and reconnect loop', async () => {
  const { first, result, read } = await open()
  // Repair a single gap immediately from the server's fresh baseline.
  await act(async () => { first.dispatchEvent(new Event('reset')) })
  expect(Stream.opened).toHaveLength(2)

  // A second invalid baseline should fall back to saved state and back off.
  act(() => { Stream.opened[1]!.dispatchEvent(new Event('reset')) })
  expect(result.current.detail?.draft).toBeUndefined()
  expect(result.current.detail?.streamCursor).toBeUndefined()
  await act(() => vi.advanceTimersByTimeAsync(4999))
  expect(read).toHaveBeenCalledTimes(2)
})

test('respects the minimum retry delay on focus and backs off after another failure', async () => {
  const { first, initial, read, result } = await open()
  act(() => first.onerror!())
  expect(result.current.reconnecting).toBe(true)
  await act(async () => { window.dispatchEvent(new Event('focus')) })
  await act(() => vi.advanceTimersByTimeAsync(4999))
  expect(Stream.opened).toHaveLength(1)

  // A second rejected attachment doubles the wait, but saved progress is still polled.
  await act(() => vi.advanceTimersByTimeAsync(1))
  act(() => Stream.opened[1]!.onerror!())
  read.mockResolvedValue({ ...initial, through: '9007199254740994' })
  await act(() => vi.advanceTimersByTimeAsync(5000))
  expect(result.current.detail?.through).toBe('9007199254740994')
  await act(() => vi.advanceTimersByTimeAsync(4999))
  expect(Stream.opened).toHaveLength(2)
  await act(() => vi.advanceTimersByTimeAsync(1))
  expect(Stream.opened).toHaveLength(3)
})

test('a notice survives a refresh for its turn and navigation discards pending reads', async () => {
  const { first, initial, read, result, rerender } = await open()
  // The notice may be delivered after a GET has already advanced past its ID.
  const data = { v: 1, turnId: initial.turn!.id, branchId: initial.branchId,
    event: { type: 'TURN_STATUS', status: 'context_omitted' } }
  act(() => { first.dispatchEvent(new MessageEvent('chatz', { lastEventId: '103-0', data: JSON.stringify(data) })) })
  await act(async () => { result.current.refresh() })
  expect(result.current.contextOmitted).toBe(true)

  // Even a late server response cannot restore a detached conversation.
  let resolve!: (value: typeof initial) => void
  read.mockReturnValueOnce(new Promise((done) => { resolve = done }))
  act(() => { result.current.refresh() })
  rerender(undefined)
  expect(first.close).toHaveBeenCalledOnce()
  expect(read.mock.lastCall![2].aborted).toBe(true)
  await act(async () => resolve(initial))
  expect(result.current.detail).toBeUndefined()
  expect(result.current.contextOmitted).toBe(false)
})
