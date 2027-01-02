import { expect, test as base, type Page, type Request } from '@playwright/test'
import events from '../../internal/preview/testdata/events-v1.json' with { type: 'json' }
import { failedDetail, runningDetail, startChat } from './chat-fixture'

const test = base.extend<{ chat: Awaited<ReturnType<typeof startChat>> }>({
  // Each test owns the upstream, including any tabs left listening at teardown.
  chat: async ({}, use) => {
    const chat = await startChat()
    try {
      await use(chat)
    } finally {
      await chat.close()
    }
  },
})

test('hydrates a partial answer, deduplicates deltas and recovers a gap without posting', async ({ page, chat }) => {
  // Resume after the latest status hint, which is newer than the text cursor.
  await page.goto('/chat/' + chat.detail.conversation.id)
  const main = page.getByRole('main')
  await expect(main.getByText('Meet on', { exact: true })).toBeVisible()
  await expect.poll(() => chat.attachments).toContain('103-0')

  // Replay one published frame twice, then append a suffix to verify the
  // duplicate was ignored even if the browser rendered both in one batch.
  const friday = events.success.find(frame => frame.data.event.delta === 'Friday')!
  chat.send('104-0', friday)
  chat.send('104-0', friday)
  chat.send('105-0', {
    event: 'agui',
    data: { ...friday.data, event: { ...friday.data.event, delta: ' at noon' } },
  })
  await expect(main.getByText('Meet on Friday at noon', { exact: true })).toBeVisible()

  // Turn-specific hints still reach the reader without becoming messages.
  const { branchId, turn } = chat.detail
  chat.send('106-0', {
    event: 'chatz',
    data: { v: 1, branchId, turnId: turn!.id, event: { type: 'TURN_STATUS', status: 'context_omitted' } },
  })
  await expect(main.getByText(/Some earlier messages/)).toBeVisible()

  // The server reports a missing delta. Only a new snapshot can supply
  // the replacement generation and a safe starting point for live updates.
  chat.detail.streamCursor = '110-0'
  chat.detail.draft = {
    ...chat.detail.draft!, generationId: 'rsp_L5x8UP9VmkQ7nJcB',
    text: 'Monday works better.', streamCursor: '109-0',
  }
  chat.send('', { event: 'reset', data: {} })
  await expect.poll(() => chat.attachments).toContain('110-0')
  await expect(main.getByText('Monday works better.', { exact: true })).toHaveCount(1)
  await expect(main).not.toContainText('Friday')
  expect(chat.writes).toEqual([])
})

test('two tabs and a cold reload converge on one saved answer without submitting work', async ({ page, chat, context }) => {
  const url = '/chat/' + chat.detail.conversation.id
  await page.goto(url)
  await expect.poll(() => chat.attachments.length).toBeGreaterThan(0)

  // A second tab and then a full reload must both start from the partial snapshot.
  const other = await context.newPage()
  await other.goto(url)
  await expect(other.getByText('Meet on', { exact: true })).toBeVisible()
  await expect.poll(() => chat.attachments.length).toBeGreaterThan(1)
  const initial = chat.attachments.length
  await other.reload()
  await expect(other.getByText('Meet on', { exact: true })).toBeVisible()
  await expect.poll(() => chat.attachments.length).toBeGreaterThan(initial)

  // Drop the final delta. The terminal hint should load the committed
  // answer over the partial preview in both tabs.
  const { draft, turn, messages, branches, conversation } = chat.detail
  messages.push({
    ...messages[0]!, id: draft!.messageId, role: 'assistant', clientMessageId: null,
    parentId: draft!.parentId, content: 'Meet on Friday.',
  })
  chat.detail.draft = undefined
  chat.detail.streamCursor = '112-0'
  branches[0]!.headMessageId = draft!.messageId
  turn!.state = conversation.status = 'complete'
  turn!.endedAt = new Date().toISOString()
  chat.send('112-0', events.success.find(frame => frame.data.event.type === 'RUN_FINISHED')!)
  for (const tab of [other, page]) {
    await tab.bringToFront()
    const main = tab.getByRole('main')
    await expect(main.getByText('When should we meet?', { exact: true })).toHaveCount(1)
    await expect(main.getByText('Meet on Friday.', { exact: true })).toHaveCount(1)
    await expect(main.getByText('Meet on', { exact: true })).toHaveCount(0)
  }
  expect(chat.writes).toEqual([])
})

test('Retry after an interrupted answer opens a fork only in the initiating tab', async ({ page, chat, context }) => {
  // Both tabs start with the same saved prefix. The replacement branch
  // shares its input and has a distinct answer, turn and URL.
  chat.detail = failedDetail()
  const { conversation, turn, messages, branches } = chat.detail
  const original = '/chat/' + conversation.id
  const fork = 'brn_Yu7V1Q3yRg56Wm8T'
  const nextTurn = 'trn_Yu7V1Q3yRg56Wm8T'
  const answer = { ...messages[1]!, originBranchId: fork, id: 'msg_Yu7V1Q3yRg56Wm8T',
    content: 'Monday at 10 works.', disposition: 'complete', turnId: nextTurn }
  await context.route('/api/conversations/' + conversation.id + '?branch=' + fork, route => route.fulfill({ json: {
    ...chat.detail, branchId: fork,
    branches: [...branches, { ...branches[0]!, id: fork, headMessageId: answer.id }],
    messages: [messages[0], answer], turn: { ...turn, id: nextTurn, branchId: fork, state: 'complete' },
  } }))
  const other = await context.newPage()
  await other.goto(original)
  await expect(other.getByText(messages[1]!.content)).toBeVisible()
  await page.bringToFront()
  await page.goto(original)

  // Simulate a lost response. The next explicit click must reuse the
  // command key, even after a visibility check remounts the workspace.
  const attempts: Request[] = []
  await page.route('/api/conversations/' + conversation.id + '/turns/' + turn!.id + '/retry', route => {
    attempts.push(route.request())
    if (attempts.length === 1) return route.fulfill({ status: 503 })
    // The fork now has the latest saved activity and no unread changes.
    conversation.lastActiveBranchId = fork
    conversation.status = 'complete'
    return route.fulfill({ status: 202, json: {
      commandId: 'cmd_Yu7V1Q3yRg56Wm8T', commandSeq: '2', branchId: fork, turnId: nextTurn,
    } })
  })
  const retry = page.getByRole('button', { name: 'Retry', exact: true })
  const editor = page.getByRole('textbox', { name: 'Message' })
  await editor.fill('Unsent follow-up')
  await retry.click()
  await expect(page.getByRole('alert')).toContainText('Couldn’t confirm the retry')
  const checked = page.waitForResponse('**/auth/login')
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')))
  await checked
  await expect(editor).toHaveValue('Unsent follow-up')
  expect(attempts).toHaveLength(1)
  await retry.click()
  await expect(page).toHaveURL(original + '?branch=' + fork)
  expect(attempts).toHaveLength(2)
  const key = attempts[0]!.headers()['idempotency-key']
  expect(key).toBeTruthy()
  for (const attempt of attempts) {
    expect(attempt.method()).toBe('POST')
    expect(attempt.headers()['x-csrf-token']).toBe('authenticated')
    expect(attempt.headers()['idempotency-key']).toBe(key)
    expect(attempt.postDataJSON()).toEqual({})
  }

  // Only the new answer follows the prompt. The draft remains editable
  // without leaking it into browser history or sending a second prompt.
  const main = page.getByRole('main')
  await expect(main.getByText(answer.content)).toBeVisible()
  await expect(main.getByText(messages[0]!.content)).toHaveCount(1)
  await expect(main).not.toContainText(messages[1]!.content)
  await expect(retry).toHaveCount(0)
  await expect(editor).toHaveValue('Unsent follow-up')
  expect(await page.evaluate(() => JSON.stringify(history.state))).not.toContain('Unsent follow-up')

  // Back and a refresh in the other tab still show the original path.
  await page.goBack()
  await expect(page).toHaveURL(original)
  await expect(main.getByText(messages[1]!.content)).toBeVisible()
  await expect(editor).toHaveValue('')
  await other.bringToFront()
  await other.reload()
  await expect(other).toHaveURL(original)
  await expect(other.getByText(messages[1]!.content)).toBeVisible()

  // A fresh tab has no retry URL in its history. The sidebar must still
  // reopen the read fork without switching the original tab to that branch.
  const fresh = await context.newPage()
  await fresh.goto('/chat')
  await fresh.getByRole('link', { name: conversation.title }).click()
  await expect(fresh).toHaveURL(original + '?branch=' + fork)
  await expect(fresh.getByRole('main').getByText(answer.content)).toBeVisible()
  await expect(other).toHaveURL(original)
  expect(chat.writes).toEqual([])
})

test('Retry after a lost preview waits on the same branch and ignores repeated clicks', async ({ page, chat }) => {
  // No assistant text survived. Hold the receipt to exercise the send guard.
  const detail = chat.detail
  detail.draft = undefined
  detail.conversation.status = detail.turn!.state = 'failed'
  detail.turn!.reason = 'generation_timeout'
  detail.turn!.endedAt = new Date().toISOString()
  const original = '/chat/' + detail.conversation.id
  let release!: () => void
  const pending = new Promise<void>(resolve => { release = resolve })
  let attempts = 0
  await page.route('**/retry', async route => {
    attempts++
    await pending
    detail.retryQueued = true
    detail.conversation.status = 'queued'
    return route.fulfill({ status: 202, json: {
      commandId: 'cmd_Yu7V1Q3yRg56Wm8T', commandSeq: '2', branchId: detail.branchId, turnId: 'trn_Yu7V1Q3yRg56Wm8T',
    } })
  })
  await page.goto(original)
  const retry = page.getByRole('button', { name: 'Retry', exact: true })
  try {
    await retry.evaluate(button => {
      if (!(button instanceof HTMLButtonElement)) throw new Error('Expected the Retry button')
      button.click()
      button.click()
    })
    await expect.poll(() => attempts).toBe(1)
    await expect(retry).toBeDisabled()
  } finally {
    release()
  }

  // A queued retry has no copied input or extra branch. Reloading must
  // not resubmit it or offer a second retry of the original failure.
  await expect(page.getByText('Retry queued')).toBeVisible()
  await expect(page).toHaveURL(original)
  await page.reload()
  await expect(page.getByText('Retry queued')).toBeVisible()
  await expect(page.getByRole('main').getByText(detail.messages[0]!.content)).toHaveCount(1)
  await expect(retry).toHaveCount(0)
  expect(attempts).toBe(1)
  expect(chat.writes).toEqual([])
})

test('a follow-up typed during the first send survives navigation to the new chat', async ({ page, chat }) => {
  // Hold the first receipt until the user has started a second prompt.
  const prompt = chat.detail.messages[0]!
  let accept!: () => void
  const pending = new Promise<void>(resolve => { accept = resolve })
  await page.route('**/messages', async route => {
    prompt.clientMessageId = route.request().postDataJSON().clientMessageId
    await pending
    return route.fulfill({ status: 202, json: {
      commandId: 'cmd_7Ks9mPqR2xvN3bXY', commandSeq: '1', messageId: prompt.id,
    } })
  }, { times: 1 })

  // Pause the first snapshot separately so keystrokes land on both sides
  // of the URL change regardless of the speed of the test server.
  const path = '/api/conversations/' + chat.detail.conversation.id
  let release!: () => void
  const loading = new Promise<void>(resolve => { release = resolve })
  await page.route(path, async route => {
    await loading
    return route.continue()
  }, { times: 1 })

  await page.goto('/chat')
  const editor = page.getByRole('textbox', { name: 'Message' })
  const send = page.getByRole('button', { name: 'Send message' })
  const bubble = page.getByRole('main').getByText(prompt.content, { exact: true })
  await editor.fill(prompt.content)
  const posted = page.waitForRequest('**/messages')
  await send.click()
  try {
    await posted
    await expect(page.getByText('Sending…', { exact: true })).toBeVisible()
    await expect(bubble).toHaveCount(1)
    await editor.focus()
    await page.keyboard.type('  Friday works.')

    // Keyboard input follows browser focus. Never refocus the editor to
    // hide a remount while the new chat loads its saved history.
    const snapshot = page.waitForRequest(path)
    accept()
    await snapshot
    await expect(page).toHaveURL('/chat/' + chat.detail.conversation.id)
    await expect(bubble).toBeVisible()
    await expect(editor).toBeFocused()
    await expect(send).toBeDisabled()
    await page.keyboard.press('Shift+Enter')
    await page.keyboard.type('What about ')
    await expect(editor).toHaveValue('  Friday works.\nWhat about ')
  } finally {
    accept()
    release()
  }

  // Hydration must keep focus and the full draft. Any unintended send
  // would reach the upstream after the one-shot receipt above.
  await expect(page.getByText('Meet on', { exact: true })).toBeVisible()
  await expect(editor).toBeFocused()
  await page.keyboard.type('you? ')
  await expect(editor).toHaveValue('  Friday works.\nWhat about you? ')
  await expect(send).toBeEnabled()
  await expect(bubble).toHaveCount(1)
  expect(await page.evaluate(() => JSON.stringify(history.state))).not.toContain('Friday works')

  // An explicit New chat still gets a fresh editor.
  await page.getByRole('link', { name: 'New chat' }).click()
  await expect(editor).toHaveValue('')
  expect(chat.writes).toEqual(['/api/conversations'])
})

test('only a recoverable first read keeps the local prompt and editor visible', async ({ page, chat }) => {
  // Accept the first prompt, then simulate a temporary outage on the new chat's first read.
  const prompt = chat.detail.messages[0]!
  await page.route('**/messages', route => route.fulfill({ status: 202, json: {
    commandId: 'cmd_7Ks9mPqR2xvN3bXY', commandSeq: '1', messageId: prompt.id,
  } }))
  const path = '/api/conversations/' + chat.detail.conversation.id
  await page.route(path, route => route.fulfill({ status: 503 }))
  await page.goto('/chat')
  const editor = page.getByRole('textbox', { name: 'Message' })
  const bubble = page.getByRole('main').getByText(prompt.content, { exact: true })
  await editor.fill(prompt.content)
  await editor.press('Enter')

  // A retryable snapshot failure still allows editing, with sending blocked.
  await expect(page.getByRole('alert')).toContainText('Trying again')
  await expect(bubble).toBeVisible()
  await editor.fill('A follow-up')
  await expect(page.getByRole('button', { name: 'Send message' })).toBeDisabled()

  // A definitive failure on retry must hide the local content and controls.
  await page.route(path, route => route.fulfill({ status: 404 }))
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByText('This conversation is unavailable.')).toBeVisible()
  await expect(bubble).toHaveCount(0)
  await expect(editor).toHaveCount(0)
})

/** Fail just the passive check and verify private text stays hidden until a session is confirmed. */
async function failSessionCheck(page: Page) {
  await page.route('**/auth/login', route => route.fulfill({ status: 503 }), { times: 1 })
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')))
  await expect(page.getByRole('button', { name: 'Try again' })).toBeVisible()
  await expect(page.getByRole('textbox', { name: 'Message' })).toHaveCount(0)
}

test('a different account cannot recover the previous viewer’s draft after a failed check', async ({ page, chat }) => {
  // Both accounts open New chat at the same URL in this tab.
  await page.goto('/chat')
  const editor = page.getByRole('textbox', { name: 'Message' })
  await editor.fill('Private draft')
  await failSessionCheck(page)

  // The retry starts under the old account. The tab becomes visible
  // again after the account changes, before that first response arrives.
  await page.route('**/auth/login', route => route.fulfill({
    json: { csrfToken: 'authenticated', userId: 'usr_7Ks9mPqR2xvN3bXY' },
  }))
  let release!: () => void
  const pending = new Promise<void>(resolve => { release = resolve })
  await page.route('**/auth/login', async route => {
    await pending
    await route.fulfill({ json: { csrfToken: 'authenticated', userId: 'usr_K9mZ3pQ7bR5xV2nL' } })
  }, { times: 1 })
  const retry = page.waitForRequest('**/auth/login')
  await page.getByRole('button', { name: 'Try again' }).click()
  try {
    await retry
    await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')))
    // The latest check must establish a fresh editor even with the old response outstanding.
    await expect(editor).toHaveValue('')
  } finally {
    release()
  }
  expect(chat.writes).toEqual([])
})

test('session recovery preserves unsent text and retries the failed message only on request', async ({ page, chat }) => {
  // An empty conversation has no prior head or turn.
  const detail = chat.detail
  const prompt = detail.messages[0]!
  prompt.content = 'When should we meet?\nI can do Friday afternoon.'
  detail.messages = []
  detail.branches[0]!.headMessageId = null
  detail.turn = null
  detail.draft = undefined
  detail.streamCursor = '0-0'
  detail.conversation.status = 'idle'
  detail.conversation.title = 'New chat'
  detail.conversation.titleSource = 'initial'
  const sends: Request[] = []
  await page.route('**/messages', async route => {
    sends.push(route.request())
    if (sends.length === 1) {
      return route.fulfill({ status: 503, json: { error: 'conversations_unavailable' } })
    }
    // A receipt reserves the message ID before the prompt appears in history.
    const receipt = { commandId: 'cmd_7Ks9mPqR2xvN3bXY', commandSeq: '1', messageId: prompt.id }
    prompt.clientMessageId = route.request().postDataJSON().clientMessageId
    detail.conversation.status = 'queued'
    detail.conversation.title = 'When should we meet?'
    detail.conversation.titleSource = 'prompt'
    detail.queuedInputs = [{
      ...receipt, branchId: detail.branchId, clientMessageId: prompt.clientMessageId!,
      targetTurnId: null, content: prompt.content, createdAt: prompt.createdAt,
    }]
    return route.fulfill({ status: 202, json: receipt })
  })

  // Leave both an unconfirmed send and an unsent follow-up in the workspace.
  await page.goto('/chat')
  const editor = page.getByRole('textbox', { name: 'Message' })
  await editor.fill(prompt.content)
  await page.getByRole('button', { name: 'Send message' }).click()
  const main = page.getByRole('main')
  const bubble = main.getByText(prompt.content, { exact: true })
  await expect(page.getByRole('button', { name: 'Retry send' })).toBeVisible()
  await expect(bubble).toHaveCount(1)
  const followUp = 'Also,\nwho else is coming?'
  await editor.fill(followUp)
  await failSessionCheck(page)

  // Restoring the same account recovers both without sending either.
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(editor).toHaveValue(followUp)
  await expect(bubble).toHaveCount(1)
  expect(sends).toHaveLength(1)

  // Only an explicit retry submits again. The original key and payload
  // make a lost response safe even if the server accepted the first send.
  const accepted = page.waitForResponse(response => response.url().endsWith('/messages') && response.status() === 202)
  await page.getByRole('button', { name: 'Retry send' }).click()
  await accepted
  expect(sends).toHaveLength(2)
  const first = sends[0]!
  const retry = sends[1]!
  expect(first.headers()['x-csrf-token']).toBe('authenticated')
  expect(first.headers()['idempotency-key']).toBeTruthy()
  expect(retry.headers()['idempotency-key']).toBe(first.headers()['idempotency-key'])
  expect(retry.postDataJSON()).toEqual(first.postDataJSON())
  expect(first.postDataJSON()).toEqual({
    branchId: detail.branchId, expectedHeadId: null, text: prompt.content, clientMessageId: expect.any(String),
  })
  await expect(page).toHaveURL(new RegExp('/chat/' + detail.conversation.id))
  await expect(main.getByText('Queued', { exact: true })).toBeVisible()
  await expect(bubble).toHaveCount(1)

  // The draft proves the refresh incorporated the admission. Its parent
  // must replace both the queued prompt and any remaining local echo.
  chat.detail = runningDetail()
  chat.detail.messages = [prompt]
  chat.detail.conversation.title = detail.conversation.title
  await page.evaluate(() => window.dispatchEvent(new Event('focus')))
  await expect(main.getByText('Meet on', { exact: true })).toBeVisible()
  await expect(main.getByText('Queued', { exact: true })).toHaveCount(0)
  await expect(bubble).toHaveCount(1)
  await expect(editor).toHaveValue(followUp)
  expect(sends).toHaveLength(2)
  expect(chat.writes).toEqual(['/api/conversations'])
})

test('pages history, opens only the unread branch and renames from its saved revision', async ({ page, chat }) => {
  const { conversation, through, branchId, branches } = chat.detail
  const older = { ...conversation, title: 'An older conversation', id: 'cnv_Yu7V1Q3yRg56Wm8T', status: 'complete' }
  const path = '/api/conversations/' + conversation.id
  conversation.unreadBranchId = branchId
  conversation.unread = true
  conversation.lastBranchId = 'brn_Yu7V1Q3yRg56Wm8T'
  // Unseen work outranks a more recently active branch that is already read.
  conversation.lastActiveBranchId = conversation.lastBranchId
  branches[0]!.seenThrough = '0'
  branches.push({ ...branches[0]!, id: conversation.lastBranchId })
  const seen: unknown[] = []
  let rename: Request | undefined

  // The second page must use the server's opaque cursor. Refreshes must
  // retain it when a read acknowledgement or rename changes the first row.
  await page.route('**/api/conversations?*', route => {
    const cursor = new URL(route.request().url()).searchParams.get('after')
    if (cursor) expect(cursor).toBe('more+/=')
    return route.fulfill({ json: cursor
      ? { conversations: [older], nextCursor: null }
      : { conversations: [conversation], nextCursor: 'more+/=' } })
  })
  await page.route('**/seen', route => {
    seen.push(route.request().postDataJSON())
    conversation.unread = false
    conversation.unreadBranchId = null
    return route.fulfill({ json: { seenThrough: through } })
  })
  await page.route('**' + path, route => {
    if (route.request().method() !== 'PATCH') return route.continue()
    rename = route.request()
    conversation.title = rename.postDataJSON().title
    return route.fulfill({ status: 204 })
  })
  await page.goto('/chat')
  await page.getByRole('button', { name: 'Load more' }).click()
  await expect(page.getByRole('link', { name: older.title })).toBeVisible()
  expect(seen).toEqual([])

  // Loading the list did not mark the conversation read. Opening the
  // unseen branch acknowledges the exact saved version once.
  const selected = page.waitForRequest(req => new URL(req.url()).pathname === path)
  await page.getByRole('link', { name: /Planning our next meeting/ }).click()
  expect(new URL((await selected).url()).searchParams.get('branch')).toBe(branchId)
  await expect.poll(() => seen).toEqual([{ branchId, through }])
  await page.getByRole('button', { name: 'Rename chat' }).click()
  await page.getByRole('textbox', { name: 'Chat title' }).fill('New meeting title')
  await page.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByRole('heading', { name: 'New meeting title' })).toBeVisible()
  expect(rename?.postDataJSON()).toEqual({ revision: conversation.revision, title: 'New meeting title' })
  expect(rename?.headers()['x-csrf-token']).toBe('authenticated')
  await expect(page.getByRole('link', { name: /New meeting title/ })).toBeVisible()
  await expect(page.getByRole('link', { name: older.title })).toBeVisible()

  // The server may still return an older marker on the current snapshot.
  // Covering the transcript with the mobile drawer should not re-acknowledge it.
  await page.setViewportSize({ width: 390, height: 844 })
  await page.getByRole('button', { name: 'Open sidebar' }).click()
  await page.getByRole('button', { name: 'Close sidebar' }).click()
  await expect(page.getByRole('textbox', { name: 'Message' })).toBeVisible()
  expect(seen).toHaveLength(1)
})

test('a mobile viewer can submit a follow-up during a run and leave without stopping it', async ({ page, chat }) => {
  const { conversation, branchId, branches, turn } = chat.detail
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/chat/' + conversation.id)
  await expect(page.getByText('Working', { exact: true })).toBeVisible()

  // The currently running turn and the current saved head accompany a follow-up.
  let body: unknown
  await page.route('**/messages', route => {
    body = route.request().postDataJSON()
    return route.fulfill({ status: 422, json: { error: 'invalid_conversation' } })
  })
  await page.getByRole('textbox', { name: 'Message' }).fill('One more thing')
  await page.getByRole('button', { name: 'Send message' }).click()
  await expect(page.getByRole('alert')).toContainText('64 KiB')
  expect(body).toMatchObject({ branchId, expectedHeadId: branches[0]!.headMessageId, turnId: turn!.id })
  await page.getByRole('button', { name: 'Edit message' }).click()
  await expect(page.getByRole('textbox', { name: 'Message' })).toHaveValue('One more thing')

  // A passive session check should restore the unsent text after the lock.
  const session = page.waitForResponse('**/auth/login')
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')))
  await session
  await expect(page.getByRole('textbox', { name: 'Message' })).toHaveValue('One more thing')

  // Navigation drops the reader. No cancel, stop or retry is sent.
  await page.getByRole('button', { name: 'Open sidebar' }).click()
  await page.getByRole('link', { name: 'New chat' }).click()
  await expect(page.getByRole('heading', { name: 'New chat' })).toBeVisible()
  await expect.poll(() => chat.viewers).toBe(0)
  expect(chat.writes).toEqual([])
})
