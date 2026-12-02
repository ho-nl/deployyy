// The OpenTelemetry SDK of a Next.js process. The Dockerfile bundles this file with its packages
// into deployyy-otel.mjs, and the instrumentation file of inject-instrumentation.mjs loads it.
import { SpanKind, trace } from '@opentelemetry/api'
import { registerOTel } from '@vercel/otel'

// The nearest server span above each span of this process, and of each server span the nearest
// server span above it.
const servers = new WeakMap()
const above = new WeakMap()

// A GraphQL server, such as GraphQL Yoga or the Hive Gateway, writes spans with
// graphql.operation.name. Each server span above such a span in this process takes the operation,
// and the OTel Collector names the request after it, such as `POST graphql ChangePanel`
// (monitoring/otel-collector.yaml of kubernetes-cluster). A client span holds the operation of a
// call that the request makes.
const graphqlOperations = {
  onStart(span, parentContext) {
    const parent = trace.getSpan(parentContext)
    const server = parent && servers.get(parent)
    if (span.kind === SpanKind.SERVER) {
      servers.set(span, span)
      if (server) above.set(span, server)
    } else if (server) servers.set(span, server)
  },
  onEnd(span) {
    const name = span.attributes['graphql.operation.name']
    if (span.kind === SpanKind.CLIENT || span.kind === SpanKind.SERVER || !name) return
    const type = span.attributes['graphql.operation.type']
    for (let server = servers.get(span); server; server = above.get(server)) {
      if (server.attributes['graphql.operation.name'] !== undefined) continue
      server.setAttribute('graphql.operation.name', name)
      if (type) server.setAttribute('graphql.operation.type', type)
    }
  },
  forceFlush: async () => {},
  shutdown: async () => {},
}

registerOTel({
  spanProcessors: ['auto', graphqlOperations],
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
