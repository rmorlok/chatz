import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, expect, test } from 'vitest'
import Markdown from './Markdown'

afterEach(cleanup)

test('only explicit HTTP destinations navigate and embedded resources never load', () => {
  // Treat both raw HTML and Markdown as untrusted model output.
  const input = [
    '<img src="https://tracker.example/pixel" onerror="alert(1)">', '<script>alert(1)</script>',
    '![tracking image](https://tracker.example/pixel)',
    '[script](JaVaScRiPt:alert%281%29)', '[encoded](java&#x73;cript:alert)',
    '[data](data:text/html,test)', '[relative](/auth/login)', '[implicit](//tracker.example)',
    '[credentials](https://name:secret@example.com)', '[docs](https://example.org/docs)',
  ]
  const { container } = render(<Markdown text={input.join('\n\n')} />)

  // The only navigation leaves the chat without giving the new page access to its opener.
  expect(container.querySelector('script, img, iframe')).toBeNull()
  const link = screen.getByRole('link')
  expect(link.getAttribute('href')).toBe('https://example.org/docs')
  expect(link.getAttribute('rel')).toContain('noreferrer')
})

test('a partial code block stays literal when its closing fence arrives', () => {
  const code = '```html\n<button>literal</button>'
  const view = render(<Markdown text={code} />)
  expect(view.container.querySelector('pre code')?.textContent).toContain('<button>literal</button>')

  // A completed block must not turn the example into a live control.
  view.rerender(<Markdown text={code + '\n```\n\n**Done**'} />)
  expect(screen.queryByRole('button')).toBeNull()
  expect(screen.getByText('Done').tagName).toBe('STRONG')
})
