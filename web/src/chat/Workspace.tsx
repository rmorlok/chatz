import { lazy, Suspense, useEffect, useRef, useState, type RefObject } from 'react'
import { Link, NavLink, Outlet, useLocation, useOutletContext, useParams } from 'react-router'
import { Archive, LogOut, Menu, PanelLeft, Plug, SquarePen, X } from 'lucide-react'
import { History, useHistory } from './History'
import type { Composition } from './useSend'
import mark from '../chatz.svg'
import './workspace.css'

const Chat = lazy(() => import('./Chat'))

/** Shared across routes for one authenticated account. */
export type WorkspaceContext = {
  csrf: string
  composition: RefObject<Composition | null>
  onUnauthorized: () => void
  refreshList: () => void
  drawer: boolean
}

/** Keep the sidebar mounted as the selected conversation changes. On narrow
 * screens, the drawer takes focus and prevents reading the hidden thread. */
export function Workspace({ csrf, composition, onUnauthorized, pending, error, signOut }: {
  csrf: string, composition: RefObject<Composition | null>, onUnauthorized: () => void,
  pending: boolean, error: string, signOut: () => void
}) {
  const history = useHistory(false, onUnauthorized)
  const [drawer, setDrawer] = useState(false)
  const [collapsed, setCollapsed] = useState(false)
  const menu = useRef<HTMLButtonElement>(null)
  const close = useRef<HTMLButtonElement>(null)
  const location = useLocation()

  useEffect(() => { setDrawer(false) }, [location])
  useEffect(() => {
    if (!drawer) return
    close.current?.focus()
    /** Escape and widening the window both restore the normal layout. */
    function dismiss(event: KeyboardEvent) {
      if (event.key === 'Escape') setDrawer(false)
    }
    const wide = matchMedia('(min-width: 48rem)')
    const reset = () => setDrawer(false)
    wide.addEventListener('change', reset)
    window.addEventListener('keydown', dismiss)
    return () => {
      wide.removeEventListener('change', reset)
      window.removeEventListener('keydown', dismiss)
      menu.current?.focus()
    }
  }, [drawer])

  return <div className="workspace" data-drawer={drawer} data-collapsed={collapsed}>
    {drawer && <div className="shade" onClick={() => setDrawer(false)} />}
    <aside>
      <div className="side-top">
        <NavLink className="brand" aria-label="Chats" to="/chat" end>
          <img src={mark} alt="" width="30" height="30" />Chatz
        </NavLink>
        <button className="icon desktop" aria-label="Collapse sidebar" onClick={() => setCollapsed(true)}>
          <PanelLeft size={18} />
        </button>
        <button ref={close} className="icon mobile" aria-label="Close sidebar" onClick={() => setDrawer(false)}>
          <X size={19} />
        </button>
      </div>
      <Link className="new-chat" to="/chat" onClick={() => setDrawer(false)}>
        <SquarePen size={17} aria-hidden />New chat
      </Link>
      <div className="recent-label">Recent chats</div>
      <History history={history} />
      <nav aria-label="Workspace">
        <NavLink to="/archive"><Archive size={18} aria-hidden />Archive</NavLink>
        <NavLink to="/plugins"><Plug size={18} aria-hidden />Plugins</NavLink>
        <button className="sign-out" disabled={pending} aria-busy={pending} onClick={signOut}>
          <LogOut size={18} aria-hidden />Sign out
        </button>
        {error && <p role="alert">{error}</p>}
      </nav>
    </aside>
    <main inert={drawer}>
      <button className="icon mobile menu-toggle" ref={menu} aria-label="Open sidebar" onClick={() => setDrawer(true)}>
        <Menu size={21} />
      </button>
      {collapsed && <button className="icon desktop menu-toggle" aria-label="Expand sidebar" onClick={() => setCollapsed(false)}>
        <PanelLeft size={19} />
      </button>}
      <Outlet context={{ csrf, composition, onUnauthorized, refreshList: history.refresh, drawer } satisfies WorkspaceContext} />
    </main>
  </div>
}

/** App keys this route by the lifetime of the editor, including the
 * transition from a new chat to its assigned conversation ID. */
export function ChatRoute() {
  const { conversationId } = useParams()
  const { search } = useLocation()
  const branchId = new URLSearchParams(search).get('branch') || undefined
  const context = useOutletContext<WorkspaceContext>()
  return <Suspense fallback={<div className="panel" aria-busy="true">Loading chat…</div>}>
    <Chat id={conversationId} branchId={branchId} {...context} />
  </Suspense>
}

/** Archived conversations use a separate cursor and open in read-only mode. */
export function ArchiveRoute() {
  const { onUnauthorized } = useOutletContext<WorkspaceContext>()
  const history = useHistory(true, onUnauthorized)
  return <section className="panel"><h1>Archive</h1><History history={history} archived /></section>
}
