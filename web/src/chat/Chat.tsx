import { lazy, Suspense, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import {
  AssistantRuntimeProvider, ComposerPrimitive, MessagePrimitive, ThreadPrimitive,
  useAui, useExternalStoreRuntime, type ThreadMessageLike,
} from '@assistant-ui/react'
import { ArrowUp, Bot, Check, Clock3, CodeXml, Copy, LoaderCircle, Mail, Pencil, Plane, RotateCcw, X } from 'lucide-react'
import { ApiError, renameChat } from './api'
import type { WorkspaceContext } from './Workspace'
import { ReadMarker } from './ReadMarker'
import type { Detail, Summary, Turn } from './types'
import { useConversation } from './useConversation'
import { useSend, type Outgoing } from './useSend'
import mark from '../chatz.svg'
import illustration from '../conversation.svg'

const Markdown = lazy(() => import('./Markdown'))

/** Scope all content, callbacks and request state to one signed-in route. */
type ChatProps = WorkspaceContext & {
  id?: string
  branchId?: string
}

/** Client keys are arbitrary strings. Namespace them separately from server message IDs. */
function clientID(key: string) {
  return 'client:' + key
}

/** Keep the external-store converter stable so assistant-ui can cache unchanged rows. */
function convertMessage(message: ThreadMessageLike) {
  return message
}

/** Reuse committed rows across live deltas so assistant-ui can keep its
 * conversions and Markdown renderers for the earlier turns. */
function useMessages(detail: Detail | undefined, echo: Outgoing | undefined) {
  const saved = useMemo(() => (detail?.messages ?? []).map(m => ({
    id: m.clientMessageId ? clientID(m.clientMessageId) : m.id,
    role: m.role, content: m.content, createdAt: new Date(m.createdAt),
  })), [detail?.messages])
  return useMemo(() => {
    const messages: ThreadMessageLike[] = [...saved]
    const draft = detail?.draft
    if (draft?.text) messages.push({
      id: draft.messageId, role: 'assistant', content: draft.text, status: { type: 'running' },
    })
    // A local, queued and promoted prompt keep one identity across readbacks.
    for (const input of detail?.queuedInputs ?? []) {
      messages.push({
        id: clientID(input.clientMessageId), role: 'user', content: input.content,
        metadata: { custom: { label: 'Queued' } },
      })
    }
    if (echo) messages.push({
      id: clientID(echo.clientMessageId), role: 'user', content: echo.text,
      metadata: { custom: { label: echo.error ? '' : echo.messageId ? 'Queued' : 'Sending…' } },
    })
    return messages
  }, [saved, detail?.draft, detail?.queuedInputs, echo])
}

/** Show safe outcomes from the worker, including errors that occur after admission. */
function turnError(turn: Turn | null | undefined) {
  if (turn?.state === 'cancelled') return 'This answer was stopped.'
  if (turn?.state === 'interrupted') return 'The answer was interrupted.'
  if (turn?.state !== 'failed') return ''
  switch (turn.reason) {
    case 'input_too_large': return 'This message is too long for the model. Try a shorter message.'
    case 'empty_response': return 'The assistant returned an empty answer.'
    case 'generation_timeout': return 'The assistant ran out of time to answer.'
    case 'unsupported_model':
    case 'invalid_credentials':
    case 'agent_version_unavailable': return 'The assistant is unavailable. Contact your host.'
    default: return 'The assistant couldn’t finish this answer.'
  }
}

/** Project Chatz into assistant-ui. The server owns the run and can queue
 * another prompt while a draft streams. Only an explicit send invokes onNew. */
export default function Chat({ id, branchId, csrf, refreshList, onUnauthorized, drawer, composition }: ChatProps) {
  const view = useConversation(id, branchId, refreshList, onUnauthorized)
  const { detail, refresh } = view
  const { echo, sending, send, retrySend, dismiss, retryAnswer, retryError } =
    useSend(detail, csrf, refresh, refreshList, onUnauthorized, composition)
  const messages = useMessages(detail, echo)
  // Assigning the new chat its URL starts the first snapshot read. Keep
  // the local bubble and focused editor mounted through that read. Other
  // routes and failed access checks still need the full loading or error view.
  const localReceipt = !!echo?.messageId && echo.target?.id === id && !branchId
  const unavailable = !!view.error && !view.reconnecting
  const showLoadState = !!id && !detail && (!localReceipt || unavailable)
  const archived = !!detail?.conversation.archivedAt
  const runtime = useExternalStoreRuntime<ThreadMessageLike>({
    messages, convertMessage,
    isDisabled: archived || showLoadState,
    // The echo blocks another send until the snapshot confirms the prompt
    // and supplies the branch head. Typing a follow-up stays enabled.
    isRunning: false,
    isSendDisabled: sending || !!echo,
    onNew: async message => {
      const part = message.content[0]
      if (part?.type === 'text') await send(part.text)
    },
  })
  // Restore only editor text. Hydration must never invoke composer.send().
  useLayoutEffect(() => {
    const editor = runtime.thread.composer
    if (composition.current?.text) editor.setText(composition.current.text)
    return () => {
      if (composition.current) composition.current.text = editor.getState().text
    }
  }, [composition, runtime])
  const [editing, setEditing] = useState<Summary>()
  const retryLoad = !detail && view.error && <button className="subtle" onClick={refresh}>Try again</button>
  const empty = !messages.length && (!id || !!detail) && !archived
  const state = view.liveStatus || detail?.turn?.state
  const busy = state === 'running' || state === 'working' || state === 'stopping'
  // A retry can wait on the same branch after a lost preview. Its old turn
  // remains the latest outcome until the worker admits the new one.
  const failure = detail?.retryQueued ? '' : turnError(detail?.turn)
  const title = detail?.conversation.title || (id && !detail ? 'Conversation' : 'New chat')

  return <AssistantRuntimeProvider runtime={runtime}>
    <ThreadPrimitive.Root className="thread" data-empty={empty}>
      <header className="thread-header">
        <h1>{title}</h1>
        {detail && !archived && <button className="icon" aria-label="Rename chat" title="Rename chat"
          onClick={() => setEditing(detail.conversation)}><Pencil size={15} /></button>}
        {view.reconnecting && <span className="reconnecting" role="status">Reconnecting…</span>}
      </header>
      {editing && <Rename chat={editing} csrf={csrf} close={() => setEditing(undefined)}
        refresh={() => { refresh(); refreshList() }} onUnauthorized={onUnauthorized} />}
      {showLoadState ? <div className="load-state" role="status">
        {view.error || 'Loading chat…'}
        {retryLoad}
      </div> : <>
        {!empty && <ThreadPrimitive.Viewport className="transcript" scrollToBottomOnRunStart={false}>
          <div className="thread-body">
            <ThreadPrimitive.Messages>{({ message }) => {
              const part = message.content[0]
              if (part?.type !== 'text') return null
              const label = message.metadata.custom.label
              return <MessagePrimitive.Root className={'bubble ' + message.role}>
                {message.role === 'user' ? <>
                  <div className="user-text">{part.text}</div>
                  {typeof label === 'string' && label && <small>{label}</small>}
                </> : <Answer text={part.text} partial={message.status?.type === 'running'} />}
              </MessagePrimitive.Root>
            }}</ThreadPrimitive.Messages>
            {view.contextOmitted && <p className="notice">Some earlier messages were left out of the context for this answer.</p>}
            {failure && <div className="notice turn-failure">
              <span role="alert">{retryError || failure}</span>
              {!archived && <button className="subtle" onClick={retryAnswer} disabled={sending || !!echo}>
                <RotateCcw size={15} aria-hidden />Retry
              </button>}
            </div>}
            {detail?.retryQueued && !archived && <div className="progress" role="status">
              <Clock3 size={15} aria-hidden />Retry queued
            </div>}
            {busy && !archived && <div className="progress" role="status">
              <LoaderCircle size={15} className="spin" />{state === 'stopping' ? 'Stopping' : 'Working'}
            </div>}
            {!busy && !archived && (state === 'waiting' || !!detail?.queuedInputs.length) &&
              <div className="progress" role="status">Waiting for the assistant</div>}
            {detail && <ReadMarker key={detail.branchId} detail={detail} paused={drawer}
              csrf={csrf} refreshList={refreshList} onUnauthorized={onUnauthorized} />}
          </div>
        </ThreadPrimitive.Viewport>}
        <div className="composer-wrap">
          {empty && <div className="welcome-chat">
            <img alt="" src={illustration} width="144" height="126" />
            <h2>What’s on your mind?</h2>
          </div>}
          {view.error && <p role="alert">{view.error} {retryLoad}</p>}
          {echo?.error && <div className="send-error" role="alert">{echo.error}
            {!echo.editable && <button className="subtle" onClick={retrySend}>Retry send</button>}
            <button className="subtle" onClick={() => {
              runtime.thread.composer.setText(echo.text)
              dismiss()
            }}>Edit message</button>
          </div>}
          {archived ? <p className="notice">This chat is archived.</p> : <Composer />}
          {empty && <Starters />}
        </div>
      </>}
    </ThreadPrimitive.Root>
  </AssistantRuntimeProvider>
}

/** A single text input handles Enter, Shift+Enter and an explicit send button. */
function Composer() {
  return <ComposerPrimitive.Root className="composer">
    <ComposerPrimitive.Input aria-label="Message" placeholder="Message Chatz…" maxRows={7}
      submitMode="enter" addAttachmentOnPaste={false} unstable_insertNewlineOnTouchEnter />
    <div className="composer-bar">
      <span><Bot size={17} aria-hidden />Scripted assistant</span>
      <ComposerPrimitive.Send aria-label="Send message" title="Send message"><ArrowUp size={20} /></ComposerPrimitive.Send>
    </div>
  </ComposerPrimitive.Root>
}

/** Let the viewer customize a sample prompt before choosing to send it. */
function Starters() {
  const aui = useAui()
  return <div className="starters">
    {[
      { icon: Plane, label: 'Plan a trip', text: 'Plan a three-day trip to Lisbon with a mix of food and architecture.' },
      { icon: Mail, label: 'Draft an email', text: 'Draft a friendly email inviting the team to a project kickoff.' },
      { icon: CodeXml, label: 'Explain code', text: 'Explain how an async function works in JavaScript with a short example.' },
    ].map(({ icon: Icon, label, text }) => <button key={label} onClick={() => {
      aui.composer.setText(text)
      document.querySelector<HTMLTextAreaElement>('.composer textarea')?.focus()
    }}><Icon size={16} aria-hidden />{label}</button>)}
  </div>
}

/** Keep streaming updates separate from copy feedback and the assistant label. */
function Answer({ text, partial }: { text: string, partial: boolean }) {
  const [copied, setCopied] = useState('')
  useEffect(() => {
    if (!copied) return
    const timer = window.setTimeout(() => setCopied(''), 2000)
    return () => window.clearTimeout(timer)
  }, [copied])

  /** Copy Markdown source only on request. Show an explicit fallback if denied. */
  async function copy() {
    try {
      await navigator.clipboard.writeText(text)
      setCopied('Copied')
    } catch {
      setCopied('Select the answer to copy it')
    }
  }

  return <>
    <div className="byline"><img src={mark} width="23" height="23" alt="" />Chatz</div>
    <Suspense fallback={<div className="plain-answer">{text}</div>}><Markdown text={text} /></Suspense>
    {!partial && <div className="answer-actions"><button className="icon" title="Copy answer" aria-label="Copy answer"
      onClick={copy}>{copied === 'Copied' ? <Check size={15} /> : <Copy size={15} />}</button>
      <span role="status">{copied}</span></div>}
  </>
}

/** Capture the revision at the beginning of the edit. A concurrent rename
 * or automatically generated title requires a fresh review before saving. */
function Rename({ chat, csrf, close, refresh, onUnauthorized }: {
  chat: Summary, csrf: string, close: () => void, refresh: () => void, onUnauthorized: () => void
}) {
  const dialog = useRef<HTMLDialogElement>(null)
  const [title, setTitle] = useState(chat.title)
  const [error, setError] = useState('')
  const [saving, setSaving] = useState(false)
  const request = useRef<AbortController | null>(null)
  useEffect(() => {
    const target = dialog.current!
    target.showModal()
    target.querySelector('input')?.select()
    return () => { request.current?.abort(); target.close() }
  }, [])

  /** Submit only a non-empty Unicode title within the server's character limit. */
  async function save() {
    if (saving) return
    if (!title.trim() || Array.from(title.trim()).length > 200) {
      setError('Use between 1 and 200 characters.')
      return
    }
    setSaving(true)
    const controller = new AbortController()
    request.current = controller
    try {
      await renameChat(chat, title.trim(), csrf, controller.signal)
      if (controller.signal.aborted) return
      refresh()
      close()
    } catch (err) {
      if (controller.signal.aborted) return
      if (err instanceof ApiError && [401, 403].includes(err.status)) onUnauthorized()
      if (err instanceof ApiError && err.status === 409) {
        refresh()
        setError('This chat changed. Close and reopen Rename chat to review the latest title.')
      } else setError('Couldn’t rename this chat. Try again.')
      setSaving(false)
    }
  }
  return <dialog ref={dialog} onCancel={close} aria-labelledby="rename-title">
    <form onSubmit={event => { event.preventDefault(); void save() }}>
      <h2 id="rename-title">Rename chat</h2>
      <button type="button" className="icon" aria-label="Close" onClick={close}><X size={18} /></button>
      <input aria-label="Chat title" value={title} onChange={event => setTitle(event.target.value)} />
      {error && <p role="alert">{error}</p>}
      <footer><button type="button" className="subtle" onClick={close}>Cancel</button>
        <button className="primary" disabled={saving}>Save</button></footer>
    </form>
  </dialog>
}
