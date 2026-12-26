import { useEffect, useEffectEvent, useRef, useState } from 'react'
import { Archive, ChevronDown, LockKeyhole, LogOut, MessageCircle, MessagesSquare, Plug } from 'lucide-react'
import { Link, Navigate, NavLink, Outlet, Route, Routes, useLocation, useNavigate, useNavigationType } from 'react-router'
import { readSession, recordNavigation, returnPath, signIn, signOut, type Session } from './auth'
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

function Workspace({ pending, error, onClick }: AuthControls) {
  return (
    <div className="workspace">
      <aside>
        <Brand />
        <nav aria-label="Workspace">
          <NavLink to="/chat"><MessagesSquare size={19} aria-hidden />Chats</NavLink>
          <NavLink to="/archive"><Archive size={19} aria-hidden />Archive</NavLink>
          <NavLink to="/plugins"><Plug size={19} aria-hidden />Plugins</NavLink>
        </nav>
        <button className="sign-out" disabled={pending} aria-busy={pending} onClick={onClick}>
          <LogOut size={18} aria-hidden />Sign out
        </button>
        {error && <p role="alert">{error}</p>}
      </aside>
      <main><Outlet /></main>
    </div>
  )
}

function EmptyPanel({ title }: { title: string }) {
  return (
    <section>
      <MessageCircle aria-hidden size={36} />
      <h1>{title}</h1>
    </section>
  )
}

const denied = 'We couldn’t sign you in. Check your invitation and use the invited account.'
const unavailable = 'Sign-in is unavailable. Please try again.'

export function App() {
  const { pathname, search } = useLocation()
  const navigate = useNavigate()
  const navigation = useNavigationType()
  const [locked, setLocked] = useState(false)
  const [session, setSession] = useState<Session>()
  const [pending, setPending] = useState(true)
  const [error, setError] = useState('')
  const [attempt, setAttempt] = useState(0)
  const checking = useRef<AbortController | null>(null)
  const signedIn = Boolean(session?.userId)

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
      if (session?.userId && current.userId !== session.userId) {
        // Never carry a previous account's conversation URL into a new session.
        navigate(current.userId ? '/chat' : '/', { replace: true })
      }
      if (current.userId) setError('')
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

  useEffect(() => {
    if (!signedIn || pending) return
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
  }, [signedIn, pending])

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
    ? <Workspace key={session.userId} pending={pending} error={error} onClick={authenticate} />
    : <SignIn pending={pending} retry={!session && !pending} onClick={authenticate}
        error={error || callbackError} />

  return (
    <Routes>
      <Route element={shell}>
        <Route index element={<Navigate to="/chat" replace />} />
        <Route path="chat" element={<EmptyPanel title="Chats" />} />
        <Route path="chat/:conversationId" element={<EmptyPanel title="Conversation" />} />
        <Route path="archive" element={<EmptyPanel title="Archive" />} />
        <Route path="plugins" element={<EmptyPanel title="Plugins" />} />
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
