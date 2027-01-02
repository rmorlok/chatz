import { expect, test } from 'vitest'
import events from '../../../internal/preview/testdata/events-v1.json'
import { runningDetail } from '../../tests/chat-fixture'
import { hydrate, receive, type Feed } from './feed'

/** Adapt a wire fixture to the browser fields consumed by the projection. */
function frame(lastEventId: string, payload: unknown) {
  return new MessageEvent<string>('message', { lastEventId, data: JSON.stringify(payload) })
}

const friday = events.success.find(({ data }) => data.event.delta === 'Friday')!.data
const replace = events.cancelled.find(({ data }) => data.event.type === 'TEXT_RESET')!.data

test('drops a cursor with its mismatched, missing or already committed draft prefix', () => {
  const detail = runningDetail()
  const draft = detail.draft!
  expect(hydrate(detail)).toBe(detail)

  // SQL and Redis can describe different moments in the same turn.
  for (const stale of [
    { ...detail, streamCursor: undefined },
    { ...detail, draft: { ...draft, parentId: 'another-head' } },
    { ...detail, draft: { ...draft, branchId: 'another-branch' } },
    { ...detail, draft: { ...draft, turnId: 'another-turn' } },
    { ...detail, draft: { ...draft, streamCursor: '110-0' } },
    { ...detail, draft: { ...draft, messageId: detail.messages[0]!.id } },
  ]) {
    expect(hydrate(stale)).toEqual({ ...detail, draft: undefined, streamCursor: undefined })
  }
})

test('one stream can skip Redis IDs, repeat deltas and carry other branches without advancing through', () => {
  // Adjacent Redis sequence numbers above the JavaScript safe integer bound remain distinct.
  const input = { detail: { ...runningDetail(), streamCursor: '104-9007199254740992' } }
  const event = frame('104-9007199254740993', friday)
  const next = receive(input, event) as Feed
  expect(next.detail.draft?.text).toBe('Meet on Friday')
  expect(receive(next, event)).toBe(next)

  // Another branch advances transport only, leaving the draft's own position untouched.
  const other = receive(next, frame('130-0', { ...friday, branchId: 'another' })) as Feed
  expect(other.detail.streamCursor).toBe('130-0')
  expect(other.detail.draft?.streamCursor).toBe(event.lastEventId)
  expect(other.detail.through).toBe(input.detail.through)
  expect(receive(other, frame('110-1', friday))).toBe(other)
})

test('a full reset replaces the old preview and only the new generation can continue it', () => {
  const before = { detail: runningDetail() }
  const replacement = { ...replace, generationId: 'new', event: { ...replace.event, text: 'See you ' } }
  const next = receive(before, frame('110-1', replacement)) as Feed
  expect(next.detail.draft?.text).toBe('See you ')

  // Reject suffixes without their matching baseline and ignore obsolete cleanup.
  expect(receive(next, frame('110-2', friday))).toBe('reset')
  const end = events.success.find(({ data }) => data.event.type === 'TEXT_MESSAGE_END')!.data
  const continued = receive(next, frame('111-1', end)) as Feed
  expect(continued.detail.draft).toBe(next.detail.draft)
  const final = receive(continued, frame('111-2', { ...friday, generationId: 'new' })) as Feed
  expect(final.detail.draft?.text).toBe('See you Friday')

  // A new start also replaces the prefix even if no TEXT_RESET arrived.
  const start = events.success.find(({ data }) => data.event.type === 'TEXT_MESSAGE_START')!.data
  const restarted = receive(final, frame('112-0', { ...start, generationId: 'latest' })) as Feed
  expect(restarted.detail.draft?.text).toBe('')
})
