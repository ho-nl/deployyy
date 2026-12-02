// The OpenTelemetry SDK of a Next.js process. The Dockerfile bundles this file with its packages
// into deployyy-otel.mjs, and the instrumentation file of inject-instrumentation.mjs loads it.
import { registerOTel } from '@vercel/otel'

registerOTel({
  instrumentationConfig: {
    fetch: {
      // Only an address inside the cluster gets the traceparent: a Service name without a dot,
      // or a name under .svc.
      propagateContextUrls: [
        /^https?:\/\/[^/?#.:]+(:\d+)?([/?#]|$)/,
        /^https?:\/\/[^/?#:]+\.svc(\.cluster\.local)?(:\d+)?([/?#]|$)/,
      ],
    },
  },
})

const graphqlDocument = /^\s*(#[^\n]*\n\s*)*(query|mutation|subscription|fragment|\{)/
const namedOperation = /\b(query|mutation|subscription)\s+([_A-Za-z][_0-9A-Za-z]*)/

// The GraphQL operation of a call: the operationName and the query of the URL (GET) or of the
// JSON body (POST).
function graphqlOperation(url, body) {
  let name = url.searchParams.get('operationName')
  let document = url.searchParams.get('query')
  if (document === null && typeof body === 'string' && body.startsWith('{')) {
    try {
      const json = JSON.parse(body)
      name ||= typeof json.operationName === 'string' ? json.operationName : null
      document = typeof json.query === 'string' ? json.query : null
    } catch {
      return undefined
    }
  }
  const isDocument = typeof document === 'string' && graphqlDocument.test(document)
  if (!isDocument && !name) return undefined
  const [, type, parsed] = (isDocument && namedOperation.exec(document)) || []
  return { name: name || parsed, type: type ?? (isDocument && /^\s*\{/.test(document) ? 'query' : undefined) }
}

// A GraphQL call has the span name of the PHP request that answers it, such as
// `GET graphql CategoryPage`. The fetch of @vercel/otel reads the name from `opentelemetry`.
const instrumentedFetch = globalThis.fetch
globalThis.fetch = function fetch(input, init) {
  if (!init?.opentelemetry?.spanName) {
    try {
      const request = input instanceof Request ? input : undefined
      const url = new URL(request ? request.url : input instanceof URL ? input.href : String(input))
      const operation = graphqlOperation(url, init?.body)
      if (operation) {
        const method = (init?.method ?? request?.method ?? 'GET').toUpperCase()
        const attributes = {}
        if (operation.name) attributes['graphql.operation.name'] = operation.name
        if (operation.type) attributes['graphql.operation.type'] = operation.type
        init = {
          ...init,
          opentelemetry: {
            ...init?.opentelemetry,
            spanName: [method, 'graphql', operation.name].filter(Boolean).join(' '),
            attributes: { ...attributes, ...init?.opentelemetry?.attributes },
          },
        }
      }
    } catch {
      // A relative or invalid URL: fetch refuses it with its own error.
    }
  }
  return instrumentedFetch(input, init)
}
