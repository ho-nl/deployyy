# syntax=docker/dockerfile:1.7
# PLATFORM BUILD RECIPE: a Node.js app that no framework recipe builds, such as
# an HTTP server or an API. The hosted build (deployyy-operator internal/build)
# overlays it into a project checkout unless the project ships its own
# Dockerfile.
#
# The image contract:
#   - target runtime: `scripts.start` of package.json of the app, run by
#     /usr/local/bin/deployyy-start as `npm start` runs it, on PORT 3000 and
#     HOSTNAME 0.0.0.0, as uid/gid 1000;
#   - the build runs `scripts.build` of package.json of the app when it exists.
#
# Build-args (the hosted build resolves them): NODE_VERSION from package.json
# `engines.node` or .nvmrc (20, 22 or 24); DEPLOYYY_APP_DIR, the root directory
# of the app inside its workspace. With DEPLOYYY_APP_DIR the build context is
# the root of the workspace (pnpm, Yarn or npm workspaces): the install runs
# there, the build and the start in DEPLOYYY_APP_DIR.
# Build-time environment arrives as the BuildKit secret `build-env`: it is
# sourced for the build and never stored in a layer.
ARG NODE_VERSION=22

FROM node:${NODE_VERSION}-bookworm-slim AS builder
# Node.js tools print colour without a terminal; the build log keeps it.
ARG FORCE_COLOR=1
ARG DEPLOYYY_APP_DIR=.
ENV COREPACK_ENABLE_DOWNLOAD_PROMPT=0 CI=1
WORKDIR /app
RUN corepack enable
# The whole tree: workspaces, patches, .yarn/ releases and postinstall code
# generation need more than the lockfile.
COPY . .
WORKDIR /app/${DEPLOYYY_APP_DIR}
RUN node -e 'if (!require("./package.json").scripts?.start) { console.error("FATAL: package.json of " + process.cwd().replace(/^\/app\/?/, "") + " has no scripts.start. Add the command that starts the server."); process.exit(1) }'
RUN --mount=type=secret,id=build-env,required=false \
    set -eu; \
    if [ -f /run/secrets/build-env ]; then set -a; . /run/secrets/build-env; set +a; \
      echo "Build variables: $(sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' /run/secrets/build-env | tr '\n' ' ')"; fi; \
    cd /app; \
    if [ -f pnpm-lock.yaml ]; then pm=pnpm; pnpm install --frozen-lockfile; \
    elif [ -f yarn.lock ]; then pm=yarn; \
      if [ "$(yarn --version | cut -d. -f1)" = "1" ]; then yarn install --frozen-lockfile; \
      else yarn install --immutable; fi; \
    elif [ -f package-lock.json ]; then pm=npm; npm ci; \
    else pm=npm; npm install; fi; \
    cd "/app/$DEPLOYYY_APP_DIR"; \
    if node -e 'process.exit(require("./package.json").scripts?.build ? 0 : 1)'; then \
      "$pm" run build; else echo "package.json has no scripts.build: no build step"; fi

FROM node:${NODE_VERSION}-bookworm-slim AS runtime
ARG DEPLOYYY_APP_DIR=.
ENV NODE_ENV=production PORT=3000 HOSTNAME=0.0.0.0 COREPACK_ENABLE_DOWNLOAD_PROMPT=0
# `npm start` without npm: the binaries of the app and of the workspace root
# on PATH, and `exec` in `sh -c`, so the server of the start command is
# process 1 and gets SIGTERM. Of a start command of several commands, such
# as `a && b`, only the first runs.
COPY --chmod=755 <<'EOF' /usr/local/bin/deployyy-start
#!/bin/sh
set -eu
start=$(node -p 'require("./package.json").scripts.start')
PATH="$PWD/node_modules/.bin:/app/node_modules/.bin:$PATH"
export PATH
echo "start: $start"
exec sh -c "exec $start"
EOF
COPY --from=builder --chown=1000:1000 /app /app
WORKDIR /app/${DEPLOYYY_APP_DIR}
# Numeric, so the kubelet can verify runAsNonRoot without a securityContext.
LABEL app.deployyy.pod-security="restricted"
USER 1000:1000
EXPOSE 3000
CMD ["/usr/local/bin/deployyy-start"]
