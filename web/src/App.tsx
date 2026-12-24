import { Archive, ChevronDown, LockKeyhole, MessageCircle, MessagesSquare, Plug } from 'lucide-react'
import { Link, Navigate, NavLink, Outlet, Route, Routes } from 'react-router'
import mark from './chatz.svg'
import illustration from './conversation.svg'

function Brand() {
  return <span className="brand"><img src={mark} alt="" width="32" height="32" />Chatz</span>
}

function SignIn() {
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
          <button disabled aria-describedby="availability">Sign in</button>
          <p id="availability">Sign-in is not available yet.</p>
          <details>
            <summary>How do I get access? <ChevronDown size={18} aria-hidden /></summary>
            <p>Ask the person hosting your demo for an invitation. Open the private link they send you to get started.</p>
          </details>
        </section>
      </main>
    </div>
  )
}

function Workspace() {
  return (
    <div className="workspace">
      <aside>
        <Brand />
        <nav aria-label="Workspace">
          <NavLink to="/chat"><MessagesSquare size={19} aria-hidden />Chats</NavLink>
          <NavLink to="/archive"><Archive size={19} aria-hidden />Archive</NavLink>
          <NavLink to="/plugins"><Plug size={19} aria-hidden />Plugins</NavLink>
        </nav>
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

export function App({ signedIn }: { signedIn: boolean }) {
  return (
    <Routes>
      <Route element={signedIn ? <Workspace /> : <SignIn />}>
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
