# syntax=docker/dockerfile:1.7
# PLATFORM BUILD RECIPE — Next.js and GraphCommerce. The hosted build
# (deployyy-operator internal/build) overlays it into a project checkout
# UNLESS the project ships its own Dockerfile (a repo-local Dockerfile wins wholesale; repo-local .platform/*
# files win per file).
#
# The image contract the deployyy GraphCommerceApp platform runs
# (deployyy-operator internal/platform/graphcommerce):
#   - target runtime: a Next.js standalone server, `node server.js` on :3000,
#     uid/gid 1001, readiness on GET /api/health, the shared ISR cache
#     volume at CACHE_DIR=/cache (set by the operator, absent = pod-local);
#   - target cache-seed: busybox + /seed/cache-seed.tar.gz, pushed as
#     `<app tag>-cache-seed`. The operator's per-build seed Job extracts it
#     onto the cache volume as uid 1001 (seedjob.go), so a release starts warm.
#
# Both images run as a non-root numeric user with no setuid helpers, so they
# run under Pod Security Standard `restricted` (docs/PSS-RESTRICTED.md).
#
# Build-args (the hosted build resolves them): NODE_VERSION from package.json
# `engines.node` or .nvmrc (20, 22 or 24), or from the build arguments of the app; DEPLOYYY_BUILD_ID, the commit sha,
# which becomes the Next build id unless the project sets generateBuildId;
# DEPLOYYY_APP_DIR, the root directory of the app inside its workspace. With
# DEPLOYYY_APP_DIR the build context is the root of the workspace (pnpm, Yarn or
# npm workspaces): the install runs there, the build in DEPLOYYY_APP_DIR, and
# the runtime image starts DEPLOYYY_APP_DIR/server.js of the standalone output.
# Build-time environment (NEXT_PUBLIC_* and GC_* values) arrives as the
# BuildKit secret `build-env`: it is sourced for the
# build and never stored in a layer.
#
# The named build context `deployyy-previous-static` holds `.next/static` and
# `.next/static-releases.json` of the previous build of the branch. The runtime
# image serves the static files of the last builds (carry-static.mjs), so a
# browser tab of an earlier build loads its chunks after a release.
ARG NODE_VERSION=22

# The OpenTelemetry SDK of the Next.js server (README, "Traces"): .platform/otel.mjs with the
# packages of .platform/otel-package.json, bundled into one file. A fixed Node.js version keeps
# the cache of this stage independent of the project.
FROM node:22-bookworm-slim AS otel
# Node.js tools print colour without a terminal; the build log keeps it.
ARG FORCE_COLOR=1
ARG DEPLOYYY_APP_DIR=.
WORKDIR /otel
COPY ${DEPLOYYY_APP_DIR}/.platform/otel-package.json package.json
COPY ${DEPLOYYY_APP_DIR}/.platform/otel-package-lock.json package-lock.json
COPY ${DEPLOYYY_APP_DIR}/.platform/otel.mjs otel.mjs
RUN npm ci --ignore-scripts --no-audit --no-fund \
    && node_modules/.bin/esbuild otel.mjs --bundle --platform=node --format=esm --target=node18 \
      --main-fields=module,main --outfile=deployyy-otel.mjs \
      --banner:js="import { createRequire } from 'node:module'; const require = createRequire(import.meta.url);"

# Empty for the first build of a branch: the hosted build replaces this stage.
FROM scratch AS deployyy-previous-static

FROM node:${NODE_VERSION}-bookworm-slim AS builder
# Node.js tools print colour without a terminal; the build log keeps it.
ARG FORCE_COLOR=1
ARG DEPLOYYY_APP_DIR=.
ENV NEXT_TELEMETRY_DISABLED=1 COREPACK_ENABLE_DOWNLOAD_PROMPT=0 CI=1
WORKDIR /app
# Node.js 25 and later ship without corepack.
RUN command -v corepack >/dev/null || npm install --global --no-audit --no-fund corepack@0.34.0; corepack enable
# The whole tree first: workspaces, patch-package patches, .yarn/ releases
# and postinstall code generation (GraphCommerce) all need more than the
# lockfile, and a partial copy fails in ways that are hard to see.
COPY . .
WORKDIR /app/${DEPLOYYY_APP_DIR}
# The platform cache handler, the Next config wrapper and the instrumentation file (docs in each file).
RUN cp .platform/cache-handler.mjs deployyy-cache-store.mjs \
    && node .platform/inject-next-config.mjs \
    && node .platform/inject-instrumentation.mjs
# The commit sha as the Next build id (inject-next-config.mjs).
ARG DEPLOYYY_BUILD_ID=""
ARG DEPLOYYY_INSTALL_COMMAND=""
ARG DEPLOYYY_INSTALL_COMMAND_B64=""
ARG DEPLOYYY_BUILD_COMMAND=""
ARG DEPLOYYY_BUILD_COMMAND_B64=""
RUN --mount=type=secret,id=build-env,required=false \
    set -eu; \
    if [ -f /run/secrets/build-env ]; then set -a; . /run/secrets/build-env; set +a; \
      echo "Build variables: $(sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' /run/secrets/build-env | tr '\n' ' ')"; fi; \
    cd /app; \
    if [ -f pnpm-lock.yaml ]; then pm=pnpm; \
    elif [ -f yarn.lock ]; then pm=yarn; \
    else pm=npm; fi; \
    if [ -n "$DEPLOYYY_INSTALL_COMMAND_B64" ]; then \
      DEPLOYYY_INSTALL_COMMAND="$(printf '%s' "$DEPLOYYY_INSTALL_COMMAND_B64" | base64 -d)"; \
    fi; \
    if [ -n "$DEPLOYYY_BUILD_COMMAND_B64" ]; then \
      DEPLOYYY_BUILD_COMMAND="$(printf '%s' "$DEPLOYYY_BUILD_COMMAND_B64" | base64 -d)"; \
    fi; \
    if [ -n "$DEPLOYYY_INSTALL_COMMAND" ]; then \
      printf '==> %s\n' "$DEPLOYYY_INSTALL_COMMAND"; \
      sh -ec "$DEPLOYYY_INSTALL_COMMAND"; \
    elif [ "$pm" = "pnpm" ]; then pnpm install --frozen-lockfile; \
    elif [ "$pm" = "yarn" ]; then \
      if [ "$(yarn --version | cut -d. -f1)" = "1" ]; then yarn install --frozen-lockfile; \
      else yarn install --immutable; fi; \
    elif [ -f package-lock.json ]; then npm ci; \
    else npm install; fi; \
    cd "/app/$DEPLOYYY_APP_DIR"; \
    PATH="$PWD/node_modules/.bin:/app/node_modules/.bin:$PATH"; export PATH; \
    if [ -n "$DEPLOYYY_BUILD_COMMAND" ]; then \
      printf '==> %s\n' "$DEPLOYYY_BUILD_COMMAND"; \
      sh -ec "$DEPLOYYY_BUILD_COMMAND"; \
    elif node -e 'process.exit(require("./package.json").scripts?.build ? 0 : 1)'; then \
      "$pm" run build; \
    else npx --no-install next build; fi; \
    test -f ".next/standalone/$DEPLOYYY_APP_DIR/server.js" || { \
      echo "FATAL: next build produced no .next/standalone/$DEPLOYYY_APP_DIR/server.js."; \
      echo "Set outputFileTracingRoot to the root of the workspace, or remove outputFileTracingRoot from next.config."; \
      exit 1; }
# Readiness is GET /api/health by default (operator compose.go; the path and
# port are project settings there). An app without the route it is probed on
# builds, but its pods never become ready.
RUN if [ -e .next/server/pages/api/health.js ] || [ -e .next/server/app/api/health/route.js ]; then \
      echo "Health route: /api/health found"; \
    else \
      echo "WARNING: no /api/health route found. A release serves traffic only after GET /api/health returns HTTP 200."; \
      echo "WARNING: add pages/api/health.(js|ts) or app/api/health/route.(js|ts), or set another health path in the project settings."; \
    fi
# The prerendered routes, in the cache handler's format, for the seed image.
RUN node .platform/seed-cache.mjs && mkdir -p public
RUN --mount=type=bind,from=deployyy-previous-static,target=/previous \
    node .platform/carry-static.mjs /previous/.next .next

# The cache seed: extracted onto the shared cache volume by the operator's
# per-build Job, which runs `sh`, `tar`, `sed` and `head` as uid 1001, and
# uploaded to Bunny Storage when Edge Storage Cache is active.
FROM busybox:1.37 AS cache-seed
ARG DEPLOYYY_APP_DIR=.
COPY --from=builder --chown=1001:1001 /app/${DEPLOYYY_APP_DIR}/cache-seed.tar.gz /seed/cache-seed.tar.gz
COPY --from=builder --chown=1001:1001 /app/${DEPLOYYY_APP_DIR}/edge-seed.tar.gz /seed/edge-seed.tar.gz
LABEL app.deployyy.pod-security="restricted"
USER 1001:1001

FROM node:${NODE_VERSION}-bookworm-slim AS runtime
ARG DEPLOYYY_APP_DIR=.
ENV NODE_ENV=production NEXT_TELEMETRY_DISABLED=1 PORT=3000 HOSTNAME=0.0.0.0
# The server needs node only: npm, npx and corepack go (fewer packages to
# patch, fewer findings in the image scan).
RUN groupadd --system --gid 1001 nextjs \
    && useradd --system --uid 1001 --gid nextjs --no-create-home --shell /usr/sbin/nologin nextjs \
    && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack \
              /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack
# The standalone output mirrors the workspace: the server is DEPLOYYY_APP_DIR/server.js.
COPY --from=builder --chown=1001:1001 /app/${DEPLOYYY_APP_DIR}/.next/standalone /app/
COPY --from=builder --chown=1001:1001 /app/${DEPLOYYY_APP_DIR}/.next/static /app/${DEPLOYYY_APP_DIR}/.next/static
COPY --from=builder --chown=1001:1001 /app/${DEPLOYYY_APP_DIR}/.next/static-releases.json /app/${DEPLOYYY_APP_DIR}/.next/static-releases.json
COPY --from=builder --chown=1001:1001 /app/${DEPLOYYY_APP_DIR}/public /app/${DEPLOYYY_APP_DIR}/public
# The cache store, which deployyy-cache-handler.mjs imports outside the bundle (inject-next-config.mjs).
COPY --from=builder --chown=1001:1001 /app/${DEPLOYYY_APP_DIR}/deployyy-cache-store.mjs /app/${DEPLOYYY_APP_DIR}/deployyy-cache-store.mjs
COPY --from=otel /otel/deployyy-otel.mjs /usr/local/lib/deployyy/deployyy-otel.mjs
# The hosted build reads `.next/static` of the previous build below this directory.
WORKDIR /app/${DEPLOYYY_APP_DIR}
# Numeric, so the kubelet can verify runAsNonRoot without a securityContext.
LABEL app.deployyy.pod-security="restricted"
USER 1001:1001
EXPOSE 3000
CMD ["node", "server.js"]
