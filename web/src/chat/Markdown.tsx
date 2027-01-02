import { memo } from 'react'
import ReactMarkdown from 'react-markdown'
import remarkGfm from 'remark-gfm'

/** Keep only explicit HTTP(S) destinations. No relative app links, protocol
 * shortcuts, credentials or control characters from model output. */
function safeLink(value: string) {
  if (!/^https?:\/\//i.test(value) || /[\s\\]/.test(value)) return ''
  try {
    const url = new URL(value)
    return url.username || url.password ? '' : url.href
  } catch {
    return ''
  }
}

/** Parse unfinished Markdown on each change to this answer. Raw HTML is
 * discarded, code is plain text and images never fetch a remote resource. */
export default memo(function Markdown({ text }: { text: string }) {
  return <div className="markdown">
    <ReactMarkdown remarkPlugins={[remarkGfm]} skipHtml urlTransform={safeLink} components={{
      a: ({ href, children }) => href
        ? <a href={href} target="_blank" rel="noopener noreferrer">{children}</a> : <>{children}</>,
      img: ({ alt }) => <>{alt}</>,
      table: ({ children }) => <div className="table-wrap"><table>{children}</table></div>,
    }}>{text}</ReactMarkdown>
  </div>
})
