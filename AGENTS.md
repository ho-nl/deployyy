# Agent rules: deployyy

Build recipes (`recipes/<line>/`: a Dockerfile plus `.platform/` support files)
that the hosted build of deployyy-operator (`internal/build`) uses.
[README.md](README.md) is the customer documentation of the recipes.

## Validate before a push

```bash
actionlint -color
shellcheck recipes/*/platform/*.sh recipes/*/platform/sendmail-tagged recipes/*/platform/bin/*
for f in recipes/*/platform/*.php; do php -l "$f"; done
for f in recipes/*/platform/*.mjs; do node --check "$f"; done
```

`.github/workflows/lint.yml` runs the same checks and fails when
`sendmail-tagged`, `otel-composer.json`, `otel-composer.lock` or
`otel-bootstrap.php` of `recipes/laravel/platform/` differs from the copy in
`recipes/magento/platform/`. Change both copies.

`recipes/magento` builds each Magento Open Source and Mage-OS line.

A recipe change reaches an app through a recipe version that pins its commit
(`build.commit` in kubernetes-cluster `platform/deployyy/catalog/recipes.yaml`).
Accept a new version on a template project first, then offer it to the other
apps (deployyy-operator `docs/RECIPES-AND-RELEASES.md` §4).

## Programs

`recipes/<recipe>/platform/bin/` holds the programs of the processes and the
release steps of a recipe. `.github/workflows/programs.yml` pushes
`ghcr.io/ho-nl/deployyy-programs:<commit>` on each push to `main`. A recipe
version names that image in `programs`, and the operator mounts the folder of
the recipe at `/platform/bin/` for hosted and manual images alike
(deployyy-operator `docs/RECIPES-AND-RELEASES.md` §3.3).

## CLI

[`cli/`](cli/README.md) holds the `deployyy` program in Go, and
[`install.sh`](install.sh) and [`install.ps1`](install.ps1) install its newest release. The CLI calls only the
public GraphQL API of the console and the terminal service
(deployyy-web `docs/adr/shell-access.md`, "The operator-gateway contract").
[`deployyy import vercel`](cli/vercel.go) also starts the Vercel CLI, which holds the sign-in at Vercel.

```bash
cd cli && gofmt -l . && go vet ./... && GOOS=windows GOARCH=amd64 go vet ./... && go test ./...
shellcheck install.sh
```

A tag `v<version>` on `main` publishes a release. Give a GitHub release of
this repository only to the CLI: `install.sh`, `install.ps1` and `deployyy update` install
the newest release.

## Rules

- `env.php` is the platform's. A project sets per-environment configuration
  with `CONFIG__…` variables, never in `env.php`.
- Build variables reach the build only. The running application reads its
  variables from the platform (deployyy-operator `docs/VARIABLES.md`).
- The operator reads the image labels `app.deployyy.*`. A new label is a
  contract with the operator: add it there in the same change.
- Every sentence a recipe prints follows the copy rules in
  deployyy-operator `AGENTS.md`.
