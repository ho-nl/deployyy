// The OpenTelemetry SDK of a Next.js process. The Dockerfile bundles this file with its packages
// into deployyy-otel.mjs, and the instrumentation file of inject-instrumentation.mjs loads it.
import http from 'node:http'
import { AsyncLocalStorage } from 'node:async_hooks'
import { SpanKind } from '@opentelemetry/api'
import { registerOTel } from '@vercel/otel'

// The incoming request of the current context: its server spans and its GraphQL operation.
const incoming = new AsyncLocalStorage()
// A GraphQL request body above this size keeps its route as name.
const BODY_LIMIT = 1 << 20

// The server spans of a GraphQL request take its operation, and the OTel Collector names the
// request after it, such as `POST graphql CategoryPage` (monitoring/otel-collector.yaml of
// kubernetes-cluster). A subscription is no request.
function nameSpans(request) {
  if (!request.operation) return
  for (const span of request.spans) {
    if (span.attributes['graphql.operation.name'] !== undefined) continue
    if (request.operation.name) span.setAttribute('graphql.operation.name', request.operation.name)
    if (request.operation.type) span.setAttribute('graphql.operation.type', request.operation.type)
  }
}

// The operation comes from the query of the URL, or from the body, which the process reads as
// the server receives it: a JSON body of `application/json`, or the document of
// `application/graphql`.
const emit = http.Server.prototype.emit
http.Server.prototype.emit = function (event, req) {
  if (event !== 'request') return emit.apply(this, arguments)
  const request = { spans: [], operation: undefined }
  try {
    request.operation = graphqlOperation(new URL(req.url, 'http://localhost'))
  } catch {}
  const type = String(req.headers['content-type'] ?? '')
  if (!request.operation && req.method === 'POST' && /json|graphql/.test(type)) {
    const chunks = []
    let size = 0
    const push = req.push
    req.push = function (chunk, encoding) {
      if (chunk === null) {
        req.push = push
        if (size <= BODY_LIMIT) {
          const body = Buffer.concat(chunks).toString('utf8')
          request.operation = type.includes('graphql') ? graphqlOperation(undefined, undefined, body) : graphqlOperation(undefined, body)
          nameSpans(request)
        }
      } else if (size <= BODY_LIMIT) {
        const buffer = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk, encoding)
        size += buffer.length
        if (size <= BODY_LIMIT) chunks.push(buffer)
      }
      return push.apply(this, arguments)
    }
  }
  return incoming.run(request, () => emit.apply(this, arguments))
}

const graphqlOperations = {
  onStart(span) {
    const request = incoming.getStore()
    if (span.kind !== SpanKind.SERVER || !request) return
    request.spans.push(span)
    nameSpans(request)
  },
  onEnd() {},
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

// The GraphQL operation of a request: the operationName and the query of the URL (GET), of the
// JSON body (POST, also the first operation of a batch), or of a document body.
function graphqlOperation(url, body, document = null) {
  let name = url?.searchParams.get('operationName') ?? null
  document ??= url?.searchParams.get('query') ?? null
  if (document === null && typeof body === 'string' && /^\s*[[{]/.test(body)) {
    try {
      let json = JSON.parse(body)
      if (Array.isArray(json)) json = json[0]
      name ||= typeof json?.operationName === 'string' ? json.operationName : null
      document = typeof json?.query === 'string' ? json.query : null
    } catch {
      return undefined
    }
  }
  const isDocument = typeof document === 'string' && graphqlDocument.test(document) && document.includes('{')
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
