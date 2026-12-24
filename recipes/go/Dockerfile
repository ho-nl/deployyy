# syntax=docker/dockerfile:1.7
# PLATFORM BUILD RECIPE: a Go HTTP or GraphQL service built into a minimal
# distroless non-root image. Overlaid into a repository checkout unless the
# project ships its own Dockerfile.
#
# Build-args:
#   - GO_VERSION (default 1.26)
#   - DEPLOYYY_APP_DIR (default .): root directory of the Go module inside a monorepo
#   - DEPLOYYY_GO_PACKAGE (default auto-detect ./cmd/server, ./cmd/*, or .)
ARG GO_VERSION=1.26

FROM golang:${GO_VERSION}-alpine AS builder
ARG DEPLOYYY_APP_DIR=.
ARG DEPLOYYY_GO_PACKAGE=""
WORKDIR /src
COPY . .
WORKDIR /src/${DEPLOYYY_APP_DIR}
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -eu; \
    pkg="${DEPLOYYY_GO_PACKAGE}"; \
    if [ -z "$pkg" ]; then \
      if [ -d ./cmd/server ]; then pkg="./cmd/server"; \
      elif [ -d ./cmd ] && [ "$(find ./cmd -mindepth 1 -maxdepth 1 -type d | wc -l)" -eq 1 ]; then pkg="./$(find ./cmd -mindepth 1 -maxdepth 1 -type d | head -n 1 | sed 's|^\./||')"; \
      else pkg="."; fi; \
    fi; \
    echo "==> go build $pkg"; \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/server "$pkg"

FROM gcr.io/distroless/static-debian12:nonroot AS runtime
COPY --from=builder /out/server /server
ENV PORT=8080
LABEL app.deployyy.pod-security="restricted"
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/server"]
