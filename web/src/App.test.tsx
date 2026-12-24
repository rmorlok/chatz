import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router'
import { afterEach, expect, test } from 'vitest'
import { App } from './App'

afterEach(cleanup)

function show(path: string, signedIn: boolean) {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <App signedIn={signedIn} />
    </MemoryRouter>,
  )
}

const conversation = '/chat/cnv_7Ks9mPqR2xvN3bXY'

test.each(['/', '/chat', conversation, '/archive', '/plugins'])(
  'signed-out visits to %s reveal only the sign-in screen',
  (path) => {
    show(path, false)
    expect(screen.getByRole('heading').textContent).toBe('Sign in to Chatz')
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(document.body.textContent).not.toContain('cnv_')
  },
)

test('the workspace keeps navigation on direct visits and route changes', () => {
  const { unmount } = show(conversation, true)
  expect(screen.getByRole('heading').textContent).toBe('Conversation')
  for (const name of ['Archive', 'Plugins', 'Chats']) {
    const link = screen.getByRole('link', { name })
    fireEvent.click(link)
    expect(link.getAttribute('aria-current')).toBe('page')
    expect(screen.getByRole('heading').textContent).toBe(name)
  }
  unmount()
  show(conversation, true)
  expect(screen.getByRole('heading').textContent).toBe('Conversation')
})

test('an unknown URL offers a route back to the sign-in screen', () => {
  show('/missing', false)
  fireEvent.click(screen.getByRole('link', { name: 'Back to Chatz' }))
  expect(screen.getByRole('heading').textContent).toBe('Sign in to Chatz')
})
