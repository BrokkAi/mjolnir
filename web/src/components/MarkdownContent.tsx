import { Check, Copy } from 'lucide-react';
import { memo, useCallback, useState, type ReactNode } from 'react';
import ReactMarkdown, { type Components, type Options } from 'react-markdown';
import rehypeSanitize, { defaultSchema } from 'rehype-sanitize';
import remarkGfm from 'remark-gfm';
import { t } from '../l10n';
import { withoutDrawControls } from '../visibleText';

export interface MarkdownContentProps {
  text: string;
  className?: string;
  compact?: boolean;
}

const SANITIZE_SCHEMA = {
  ...defaultSchema,
  protocols: {
    ...defaultSchema.protocols,
    href: ['http', 'https', 'mailto'],
  },
};

// The daemon sends agent text with its escape sequences and bidirectional
// controls removed, but Markdown decodes numeric character references, so
// `&#x202e;` becomes a real U+202E after that: in text, in a link's title, an
// image's alt text and a code block's language. This rule drops the draw
// controls (withoutDrawControls) from those, as Go's terminal Markdown renderer
// sanitizes its decoded runs again (chat_rendering.go). Code is left as written,
// as the terminal leaves it: a reference is never decoded inside code, and the
// Copy button must copy what the code holds. A reference cannot form an escape
// sequence: micromark decodes ESC and the C1 controls to U+FFFD.
interface HastNode {
  type?: string;
  tagName?: string;
  value?: string;
  properties?: Record<string, unknown>;
  children?: HastNode[];
}

function rehypeDropDrawControls() {
  const visit = (node: HastNode, inCode: boolean) => {
    const properties = node.properties;
    if (properties) {
      for (const key of ['title', 'alt']) {
        const value = properties[key];
        if (typeof value === 'string') properties[key] = withoutDrawControls(value);
      }
      if (node.tagName === 'code' && Array.isArray(properties.className)) {
        properties.className = properties.className.map((name: unknown) => (typeof name === 'string' ? withoutDrawControls(name) : name));
      }
    }
    const insideCode = inCode || node.tagName === 'code' || node.tagName === 'pre';
    if (!insideCode && node.type === 'text' && typeof node.value === 'string') node.value = withoutDrawControls(node.value);
    node.children?.forEach(child => visit(child, insideCode));
  };
  return (tree: HastNode) => visit(tree, false);
}

const REHYPE_PLUGINS: Options['rehypePlugins'] = [[rehypeSanitize, SANITIZE_SCHEMA], rehypeDropDrawControls];

function CodeBlock({ language, code }: { language?: string; code: string }) {
  const [copied, setCopied] = useState(false);

  const onCopy = useCallback(() => {
    void navigator.clipboard?.writeText(code).then(() => {
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    });
  }, [code]);

  return (
    <div className="my-2 overflow-hidden rounded-lg border border-line bg-raised [overflow-anchor:none]">
      <div className="flex items-center justify-between border-b border-line/70 px-3 py-1.5 text-xs text-muted">
        <span className="font-mono">{language || t('code')}</span>
        <button
          type="button"
          onClick={onCopy}
          aria-label={t('Copy code')}
          className="inline-flex min-h-7 items-center gap-1 rounded px-1.5 text-xs text-muted hover:bg-surface hover:text-fg"
        >
          {copied ? <Check className="size-3.5 text-ok" aria-hidden /> : <Copy className="size-3.5" aria-hidden />}
          <span>{copied ? t('Copied') : t('Copy')}</span>
        </button>
      </div>
      <pre className="overflow-x-auto overflow-y-hidden p-3 font-mono text-[13px] leading-relaxed text-fg">
        <code>{code}</code>
      </pre>
    </div>
  );
}

function extractText(children: ReactNode): string {
  if (typeof children === 'string') return children;
  if (Array.isArray(children)) return children.map(extractText).join('');
  return '';
}

const COMPONENTS: Components = {
  pre({ children }) {
    const child = Array.isArray(children) ? children[0] : children;
    if (
      child &&
      typeof child === 'object' &&
      'props' in child &&
      child.props &&
      typeof child.props === 'object'
    ) {
      const props = child.props as { className?: string; children?: ReactNode };
      const match = /language-([^\s]+)/.exec(props.className ?? '');
      const code = extractText(props.children).replace(/\n$/, '');
      return <CodeBlock language={match?.[1]} code={code} />;
    }
    return (
      <pre className="my-2 overflow-x-auto overflow-y-hidden rounded-lg border border-line bg-raised p-3 font-mono text-[13px] leading-relaxed [overflow-anchor:none]">
        {children}
      </pre>
    );
  },
  code({ className, children, ...rest }) {
    const isBlock = Boolean(className?.includes('language-'));
    if (isBlock) {
      return (
        <code className={className} {...rest}>
          {children}
        </code>
      );
    }
    return (
      <code className="rounded bg-raised px-1.5 py-0.5 font-mono text-[0.9em] text-fg" {...rest}>
        {children}
      </code>
    );
  },
  a({ href, children, ...rest }) {
    return (
      <a
        href={href}
        target="_blank"
        rel="noopener noreferrer"
        className="text-accent underline decoration-accent/50 underline-offset-2 hover:decoration-accent"
        {...rest}
      >
        {children}
      </a>
    );
  },
  table({ children }) {
    return (
      <div className="my-2 overflow-x-auto overflow-y-hidden rounded-lg border border-line [overflow-anchor:none]">
        <table className="w-full border-collapse text-left text-xs">{children}</table>
      </div>
    );
  },
  th({ children }) {
    return (
      <th className="border-b border-line bg-raised px-2.5 py-1.5 font-semibold text-fg">
        {children}
      </th>
    );
  },
  td({ children }) {
    return <td className="border-b border-line/60 px-2.5 py-1.5 align-top">{children}</td>;
  },
  blockquote({ children }) {
    return (
      <blockquote className="my-2 border-l-2 border-accent/60 pl-3 text-muted">
        {children}
      </blockquote>
    );
  },
  ul({ children }) {
    return <ul className="my-1.5 list-disc space-y-1 pl-5">{children}</ul>;
  },
  ol({ children }) {
    return <ol className="my-1.5 list-decimal space-y-1 pl-5">{children}</ol>;
  },
  h1({ children }) {
    return <h1 className="mt-3 mb-1.5 text-base font-semibold text-fg">{children}</h1>;
  },
  h2({ children }) {
    return <h2 className="mt-3 mb-1 text-[15px] font-semibold text-fg">{children}</h2>;
  },
  h3({ children }) {
    return <h3 className="mt-2.5 mb-1 text-sm font-semibold text-fg">{children}</h3>;
  },
  p({ children }) {
    return <p className="my-1.5 first:mt-0 last:mb-0">{children}</p>;
  },
  hr() {
    return <hr className="my-3 border-line" />;
  },
};

// A heading, disclosure or button can contain emphasis and code, but
// must not acquire a nested link, code-copy button or block element.
export const InlineMarkdown = memo(function InlineMarkdown({ text }: { text: string }) {
  return (
    <ReactMarkdown
      remarkPlugins={[remarkGfm]}
      rehypePlugins={REHYPE_PLUGINS}
      components={COMPONENTS}
      allowedElements={['strong', 'em', 'del', 'code', 'br']}
      unwrapDisallowed
    >
      {text}
    </ReactMarkdown>
  );
});

export const MarkdownContent = memo(function MarkdownContent({
  text,
  className = '',
  compact = false,
}: MarkdownContentProps) {
  return (
    <div
      className={`min-w-0 break-words text-fg ${compact ? 'text-[13px] leading-snug' : 'text-[14.5px] leading-relaxed'} ${className}`}
    >
      <ReactMarkdown
        remarkPlugins={[remarkGfm]}
        rehypePlugins={REHYPE_PLUGINS}
        components={COMPONENTS}
      >
        {text}
      </ReactMarkdown>
    </div>
  );
});
