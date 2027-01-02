import { createRef, useEffect, useEffectEvent, useRef, useState } from 'react'
import { ChevronDown, LockKeyhole, Plug } from 'lucide-react'
import { Link, Navigate, Route, Routes, useLocation, useNavigate, useNavigationType } from 'react-router'
import { readSession, recordNavigation, returnPath, signIn, signOut, type Session } from './auth'
import { ArchiveRoute, ChatRoute, Workspace } from './chat/Workspace'
import type { Composition } from './chat/useSend'
import mark from './chatz.svg'
import illustration from './conversation.svg'

function Brand() {
  return <span className="brand"><img src={mark} alt="" width="32" height="32" />Chatz</span>
}

type AuthControls = {
  pending: boolean
  error: string
  onClick: () => void
}

function SignIn({ pending, error, onClick, retry }: AuthControls & { retry: boolean }) {
  return (
    <div className="welcome">
      <header>
        <Brand />
        <span className="access"><LockKeyhole size={15} aria-hidden />Invite only</span>
      </header>
      <main>
        <img className="illustration" src={illustration} alt="" width="480" height="420" />
        <section aria-labelledby="sign-in">
          <h1 id="sign-in">Sign in to Chatz</h1>
          <p>Use the account that received your invitation.</p>
          <button disabled={pending} aria-busy={pending} onClick={onClick}>
            {retry ? 'Try again' : 'Sign in'}
          </button>
          {error && <p role="alert">{error}</p>}
          <details>
            <summary>How do I get access? <ChevronDown size={18} aria-hidden /></summary>
            <p>Ask the person hosting your demo for an invitation. Open the private link they send you to get started.</p>
          </details>
        </section>
      </main>
    </div>
  )
}

const denied = 'We couldn’t sign you in. Check your invitation and use the invited account.'
const unavailable = 'Sign-in is unavailable. Please try again.'

/** Only the first send and Retry intentionally carry an editor to a new
 * location. Match the previous entry once, so going Back from a retry fork
 * cannot expose its draft or retry keys on the original branch. */
function useComposition(owner?: string) {
  const { key, state } = useLocation()
  const navigation = useNavigationType()
  const [editor, setEditor] = useState(() => ({ owner, key, draft: createRef<Composition>() }))
  if (editor.owner !== owner || editor.key !== key) {
    // Switch before rendering the new route's children, including on an
    // account change while a previous draft is still held in memory.
    const carry = editor.owner === owner && navigation !== 'POP' && state?.compositionKey === editor.key
    setEditor({ owner, key, draft: carry ? editor.draft : createRef<Composition>() })
  }
  return editor.draft
}

/** Gate private routes on a verified session and discard account state at each identity change. */
export function App() {
  const { pathname, search, key, state } = useLocation()
  const navigate = useNavigate()
  const navigation = useNavigationType()
  const [locked, setLocked] = useState(false)
  const [session, setSession] = useState<Session>()
  // Ownership survives an inconclusive check. Only a verified session can
  // render the workspace or supply credentials for a request.
  const [confirmedUserId, setConfirmedUserId] = useState<string>()
  const [pending, setPending] = useState(true)
  const [error, setError] = useState('')
  const [attempt, setAttempt] = useState(0)
  const checking = useRef<AbortController | null>(null)
  const signedIn = Boolean(session?.userId)
  // The first send keeps the mounted runtime. A retry fork restores the
  // editor text into a fresh runtime with its own branch history.
  const compositionKey = navigation === 'REPLACE' ? state?.compositionKey ?? key : key
  const composition = useComposition(confirmedUserId)

  // A late focus response must never overwrite a newer navigation or logout.
  const checkSession = useEffectEvent(async (activity = false) => {
    checking.current?.abort()
    const controller = new AbortController()
    checking.current = controller
    const { signal } = controller
    try {
      if (activity && session?.userId && await recordNavigation(session.csrfToken, signal)) return
      const current = await readSession(signal)
      if (signal.aborted) return
      if (confirmedUserId && current.userId !== confirmedUserId) {
        // Never carry a previous account's conversation URL into a new session.
        navigate(current.userId ? '/chat' : '/', { replace: true })
      }
      if (current.userId) setError('')
      setConfirmedUserId(current.userId)
      setSession(current)
    } catch {
      if (signal.aborted) return
      setSession(undefined)
      setError(unavailable)
    } finally {
      if (!signal.aborted) {
        checking.current = null
        setLocked(document.hidden)
        setPending(false)
      }
    }
  })

  useEffect(() => {
    // Strict Mode immediately cleans up the first mount. Let it finish before
    // issuing a request, since even an aborted response can set a login cookie.
    let active = true
    queueMicrotask(() => {
      if (active) void checkSession()
    })
    // Back/forward cache can restore a previous user's page after logout.
    function restored(event: PageTransitionEvent) {
      if (event.persisted) location.reload()
    }
    window.addEventListener('pageshow', restored)
    return () => {
      active = false
      checking.current?.abort()
      window.removeEventListener('pageshow', restored)
    }
  }, [attempt])

  useEffect(() => {
    // Include direct loads through Vite. Account redirects and passive
    // rechecks must not keep an idle session alive.
    if (signedIn && pathname !== '/' && navigation !== 'REPLACE' && !document.hidden) {
      void checkSession(true)
    }
  }, [signedIn, pathname, navigation])

  // During Try again the session is unset, but a draft may still belong
  // to the last viewer. Another tab switch must supersede the retry before
  // its older response can restore that viewer's private workspace.
  const recheckingOwner = !!confirmedUserId && !session && pending
  useEffect(() => {
    if (!recheckingOwner && (!signedIn || pending)) return
    function visibilityChanged() {
      setLocked(true)
      if (document.hidden) checking.current?.abort()
      else void checkSession()
    }
    function focused() {
      // Focus may arrive between pointer down and click. Do not unmount
      // the visible workspace or disable the control being clicked.
      if (!document.hidden) void checkSession()
    }
    document.addEventListener('visibilitychange', visibilityChanged)
    window.addEventListener('focus', focused)
    return () => {
      document.removeEventListener('visibilitychange', visibilityChanged)
      window.removeEventListener('focus', focused)
    }
  }, [signedIn, pending, recheckingOwner])

  async function authenticate() {
    checking.current?.abort()
    setPending(true)
    setError('')
    if (!session) {
      setAttempt((previous) => previous + 1)
      return
    }
    try {
      if (session.userId) {
        await signOut(session.csrfToken)
        setConfirmedUserId(undefined)
        setSession(undefined)
      } else {
        const result = await signIn(session.csrfToken, returnPath(pathname, search))
        if (result === 'expired') {
          // Refresh the anonymous cookie and CSRF token. Keep the invite in
          // memory and wait for a new click before submitting it again.
          setSession(undefined)
          setError('This sign-in page expired. Please select Sign in again.')
          setAttempt((previous) => previous + 1)
        } else if (result === 'invalid-invitation') {
          setError('This invitation is no longer valid. If you’ve signed in before, select Sign in again. Otherwise, ask for a new invitation.')
          setPending(false)
        } else if (result === 'denied') {
          setError(denied)
          setPending(false)
        }
      }
    } catch {
      setError(session.userId ? 'We couldn’t sign you out. Please try again.' : unavailable)
      setPending(false)
    }
  }

  if (signedIn && locked) return <main className="missing" aria-busy="true">Checking your session…</main>

  const callbackError = new URLSearchParams(search).get('error') === 'login' && !pending
    ? denied + ' If this is your first visit, reopen your invitation link.'
    : ''
  const shell = session?.userId
    ? <Workspace key={session.userId} csrf={session.csrfToken} pending={pending} error={error} composition={composition}
        signOut={authenticate} onUnauthorized={() => setAttempt(value => value + 1)} />
    : <SignIn pending={pending} retry={!session && !pending} onClick={authenticate}
        error={error || callbackError} />

  return (
    <Routes>
      <Route element={shell}>
        <Route index element={<Navigate to="/chat" replace />} />
        <Route path="chat/:conversationId?" element={<ChatRoute key={compositionKey} />} />
        <Route path="archive" element={<ArchiveRoute />} />
        <Route path="plugins" element={<section className="panel"><h1>Plugins</h1>
          <p><Plug size={18} aria-hidden /> The connector marketplace is coming soon.</p>
        </section>} />
      </Route>
      <Route
        path="*"
        element={
          <main className="missing">
            <h1>Page not found</h1>
            <Link to="/">Back to Chatz</Link>
          </main>
        }
      />
    </Routes>
  )
}
