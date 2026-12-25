# deployyy CLI

1. Install the CLI in `~/.local/bin`:

   macOS and Linux:

   ```bash
   curl -fsSL https://raw.githubusercontent.com/ho-nl/deployyy/main/install.sh | sh
   ```

   Windows (PowerShell):

   ```powershell
   irm https://raw.githubusercontent.com/ho-nl/deployyy/main/install.ps1 | iex
   ```

2. Sign in through the browser:

   ```bash
   deployyy login
   ```

3. Read the commands:

   ```bash
   deployyy --help
   deployyy shell --help
   ```

## Development

The help of each command is the documentation of the CLI. A fact about a command goes into its `Long`, its `Example` or the description of its flag, never into this file.

```bash
cd cli
go test ./...
go run . graphql '{ viewer { preferredLoginName } }'
```

[`cli_test.go`](cli_test.go) checks that each command has a description and each command with arguments an example, and runs sign-in, `environments`, `graphql`, `shell`, `logs`, `files upload`, `database import` and `update` against a stub of the console, the sign-in service, the terminal service, the object store, the release server and the rclone downloads.

A tag `v<version>` on `main` starts [`cli.yml`](../.github/workflows/cli.yml). The workflow publishes the programs for macOS, Linux and Windows with `SHA256SUMS` as a GitHub release. Each GitHub release of this repository is a release of the CLI: [`install.sh`](../install.sh), [`install.ps1`](../install.ps1) and `deployyy update` install the newest one.
