# syntax=docker/dockerfile:1.7
# PLATFORM BUILD RECIPE: a Node.js app that no framework recipe builds, such as
# Remix, React Router, Astro, Nuxt, an HTTP server or an API. The hosted build
# (deployyy-operator internal/build) overlays it into a project checkout unless
# the project ships its own Dockerfile.
#
# The image contract:
#   - target runtime: runs the start command passed to /usr/local/bin/deployyy-start
#     (or `scripts.start` of package.json, or static files from DEPLOYYY_OUTPUT_DIRECTORY)
#     on PORT 3000 and HOSTNAME 0.0.0.0, as uid/gid 1000;
#   - the build runs DEPLOYYY_INSTALL_COMMAND (else lockfile install) and
#     DEPLOYYY_BUILD_COMMAND (else `scripts.build` of package.json when present).
#
# Build-args (the hosted build resolves them): NODE_VERSION from package.json
# `engines.node` or .nvmrc (20, 22 or 24), or from the build arguments of the app; DEPLOYYY_APP_DIR, the root directory
# of the app inside its workspace; DEPLOYYY_INSTALL_COMMAND, DEPLOYYY_BUILD_COMMAND
# and DEPLOYYY_OUTPUT_DIRECTORY from the app recipe choices. With DEPLOYYY_APP_DIR
# the build context is the root of the workspace (pnpm, Yarn or npm workspaces):
# the install runs there, the build and the start in DEPLOYYY_APP_DIR.
# Build-time environment arrives as the BuildKit secret `build-env`: it is
# sourced for the build and never stored in a layer.
ARG NODE_VERSION=22

FROM node:${NODE_VERSION}-bookworm-slim AS builder
# Node.js tools print colour without a terminal; the build log keeps it.
ARG FORCE_COLOR=1
ARG DEPLOYYY_APP_DIR=.
ARG DEPLOYYY_INSTALL_COMMAND=""
ARG DEPLOYYY_INSTALL_COMMAND_B64=""
ARG DEPLOYYY_BUILD_COMMAND=""
ARG DEPLOYYY_BUILD_COMMAND_B64=""
ARG DEPLOYYY_OUTPUT_DIRECTORY=""
ENV COREPACK_ENABLE_DOWNLOAD_PROMPT=0 CI=1
WORKDIR /app
# Node.js 25 and later ship without corepack.
RUN command -v corepack >/dev/null || npm install --global --no-audit --no-fund corepack@0.34.0; corepack enable
# The whole tree: workspaces, patches, .yarn/ releases and postinstall code
# generation need more than the lockfile.
COPY . .
WORKDIR /app/${DEPLOYYY_APP_DIR}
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
    else echo "package.json has no scripts.build: no build step"; fi; \
    if [ -n "$DEPLOYYY_OUTPUT_DIRECTORY" ]; then \
      test -d "$DEPLOYYY_OUTPUT_DIRECTORY" || { \
        echo "FATAL: output directory $DEPLOYYY_OUTPUT_DIRECTORY does not exist after build."; \
        exit 1; }; \
      echo "Output directory: $DEPLOYYY_OUTPUT_DIRECTORY"; \
    elif ! node -e 'process.exit(require("./package.json").scripts?.start ? 0 : 1)'; then \
      echo "Notice: package.json has no scripts.start. Configure a Start command or Output directory in the app recipe."; \
    fi

FROM node:${NODE_VERSION}-bookworm-slim AS runtime
ARG DEPLOYYY_APP_DIR=.
ARG DEPLOYYY_OUTPUT_DIRECTORY=""
ENV NODE_ENV=production PORT=3000 HOSTNAME=0.0.0.0 COREPACK_ENABLE_DOWNLOAD_PROMPT=0 DEPLOYYY_OUTPUT_DIRECTORY=${DEPLOYYY_OUTPUT_DIRECTORY}
# Starts the command passed as arguments, else package.json scripts.start, else
# the static server when DEPLOYYY_OUTPUT_DIRECTORY is set. Simple commands exec
# directly as PID 1; compound commands (&&, ;, |, etc.) run in their own process
# group with set -e and forward SIGTERM/SIGINT cleanly.
COPY --chmod=755 <<'EOF' /usr/local/bin/deployyy-start
#!/bin/sh
set -eu
if [ "$#" -gt 0 ]; then
  start="$*"
elif [ -n "${DEPLOYYY_OUTPUT_DIRECTORY:-}" ]; then
  exec node /usr/local/lib/deployyy/static-server.mjs
else
  start=$(node -e 'const s = require("./package.json").scripts?.start; if (typeof s === "string") process.stdout.write(s)' 2>/dev/null || true)
fi
if [ -z "$start" ]; then
  echo "FATAL: no start command configured and package.json has no scripts.start." >&2
  exit 1
fi
PATH="$PWD/node_modules/.bin:/app/node_modules/.bin:$PATH"
export PATH
echo "start: $start"
case "$start" in
  *[';&|<>()`$']*|*"
"*)
    setsid sh -ec "$start" &
    child=$!
    trap 'kill -TERM -- -"$child" 2>/dev/null || kill -TERM "$child" 2>/dev/null || true' TERM INT
    rc=0
    wait "$child" || rc=$?
    if [ "$rc" -gt 128 ]; then
      wait "$child" || rc=$?
    fi
    exit "$rc"
    ;;
  *)
    exec sh -c "exec $start"
    ;;
esac
EOF
COPY --from=builder --chown=1000:1000 /app /app
COPY --from=builder --chown=1000:1000 /app/${DEPLOYYY_APP_DIR}/.platform/static-server.mjs /usr/local/lib/deployyy/static-server.mjs
WORKDIR /app/${DEPLOYYY_APP_DIR}
# Numeric, so the kubelet can verify runAsNonRoot without a securityContext.
LABEL app.deployyy.pod-security="restricted"
USER 1000:1000
EXPOSE 3000
CMD ["/usr/local/bin/deployyy-start"]
