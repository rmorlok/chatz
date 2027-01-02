import { act, cleanup, renderHook } from '@testing-library/react'
import { afterEach, expect, test, vi } from 'vitest'
import { runningDetail } from '../../tests/chat-fixture'
import * as api from './api'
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

/** Mount a viewer whose snapshot and connection clock are test-controlled. */
async function open() {
  vi.useFakeTimers()
  vi.stubGlobal('EventSource', Stream)
  const initial = runningDetail()
  const read = vi.spyOn(api, 'getDetail').mockResolvedValue(initial)
  const refreshList = vi.fn()
  const unauthorized = vi.fn()
  const hook = renderHook((id?: string) => useConversation(id, undefined, refreshList, unauthorized),
    { initialProps: initial.conversation.id })
  await act(async () => {})
  return { ...hook, initial, read, refreshList, unauthorized, first: Stream.opened[0]! }
}

test('polls during work, stops on a missed completion and rechecks authorization on focus', async () => {
  const { initial, first, read, refreshList, unauthorized, result } = await open()
  expect(first.url).toMatch(/events\?after=103-0$/)

  // The worker settled but the terminal frame disappeared.
  read.mockResolvedValue({
    ...initial, draft: undefined, turn: { ...initial.turn!, state: 'complete' },
    conversation: { ...initial.conversation, status: 'complete' },
  })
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
  const { first, result } = await open()
  act(() => first.onerror!())
  expect(result.current.reconnecting).toBe(true)
  await act(async () => { window.dispatchEvent(new Event('focus')) })
  await act(() => vi.advanceTimersByTimeAsync(4999))
  expect(Stream.opened).toHaveLength(1)

  // A second rejected attachment doubles the wait.
  await act(() => vi.advanceTimersByTimeAsync(1))
  act(() => Stream.opened[1]!.onerror!())
  await act(() => vi.advanceTimersByTimeAsync(9999))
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
