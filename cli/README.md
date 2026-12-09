# deployyy CLI

1. Install the CLI in `~/.local/bin`:

   ```bash
   curl -fsSL https://raw.githubusercontent.com/ho-nl/deployyy/main/install.sh | sh
   ```

2. Sign in through the browser:

   ```bash
   deployyy login
   ```

3. List the environments that you can reach, below a team, a project or an app:

   ```bash
   deployyy environments acme/shop
   ```

   ```text
   acme/shop/magento/main          production  ready     https://shop.deployyy.app
   acme/shop/magento/feature/cart  preview     sleeping  https://cart--shop.deployyy.app
   ```

   Each line holds the path `<team>/<project>/<app>/<branch>` that `shell`, `logs` and `database import` take, the level, the state and the address. A sleeping preview wakes at the first request. A request without `text/html` in `Accept` waits up to 8 seconds, and then gets a 503 with `Retry-After` until the preview is awake.

4. Run a query, a mutation or a subscription of the GraphQL API of Deployyy:

   ```bash
   deployyy graphql '{ viewer { teams { nodes { slug } } } }'
   ```

   ```bash
   deployyy graphql 'mutation ($input: EnvironmentRestartInput!) { environmentRestart(input: $input) { changeId } }' -v 'input={"environmentId":"<id>"}'
   ```

   ```bash
   deployyy graphql -v team=acme < projects.graphql
   ```

   ```bash
   deployyy graphql 'subscription ($id: ID!) { nodeUpdates(id: $id) { type } }' -v id=<id>
   ```

   `-v name=value` sets a variable. A JSON value keeps its type, and each other value is a string. The command prints `data` and `errors` of the response and exits with 1 when the response has errors. A subscription prints each event as one line until the API ends the stream or Ctrl-C.

5. Open a shell in an environment, named as `<team>/<project>/<app>/<branch>`:

   ```bash
   deployyy shell acme/shop/magento/main
   ```

   The shell runs in a new instance of the environment, with the build, the variables and the shared files of the environment. The CLI names a production environment before the shell starts. Each terminal window on your machine has its own terminal in the shell, so a script or a second window does not take over your terminal. `exit` in the last terminal ends the instance at once.

   The CLI prints what the shell waits for, such as a wake or a data move of the environment. A shell that does not open within 5 minutes is cancelled, and the CLI prints the address of the shell in the console.

   `--instance <name>` opens the shell on a running instance, such as the instance that wrote a file in `var/log`. `Environment.instances` of the API lists the names. `deployyy logs` prints the log lines of each instance.

6. Run commands from a script or an agent. The CLI prints the output of the commands and exits with the status of the last command:

   ```bash
   echo 'bin/magento indexer:status' | deployyy shell acme/shop/magento/main
   ```

   Each script starts in the working directory of the app, with the variables of the environment. The instance stays for 15 minutes after the script or a terminal disconnects, so the next script starts at once. Ctrl-C stops the running script.


7. Print the log lines of an environment, or of each environment below a team, a project or an app:

   ```bash
   deployyy logs acme/shop/magento/main --level error,critical --since 24h
   deployyy logs acme/shop --source magento-web --search SQLSTATE -f
   deployyy logs acme/shop --grep 'SQLSTATE\[(23000|40001)\]' --grep deadlock -i --grep-v 'GET /health'
   deployyy logs acme/shop --except-level debug,info --except-source database
   deployyy logs acme/shop/magento --change gid://deployyy/DeployyyBuild/shop-magento-1a2b3c4d5e6f-0a1b2c3d
   ```

   Each line holds the time, the level, the environment below the scope, the source and the text, oldest first. The lines of a scope also hold the output of the steps of its changes, such as a build: the source of such a line is its step, such as `build`. A JSON line prints its message as the text, and its other keys as `name=value`. The CLI prints each page of 1,000 lines when the page arrives. `-f` prints each new line until Ctrl-C.

   | Option | Use |
   | --- | --- |
   | `--level error,warning` | The levels: `debug`, `info`, `warning`, `error`, `critical` and `unknown`. Without the option, each level. |
   | `--source magento-web` | A source, such as a process or a service. Repeat the option for more sources. |
   | `--except-level debug,info` | The levels to leave out. |
   | `--except-source database` | A source to leave out. Repeat the option for more sources. |
   | `--change <id>` | A change of the scope, such as a build: the output of its steps. Repeat the option for more changes. `--json` prints the ID of the change of each line. |
   | `--except-change <id>` | A change whose output to leave out. Repeat the option for more changes. |
   | `--search SQLSTATE` | The text that each line holds. |
   | `--grep 'SQLSTATE\[23000\]'` | An [RE2](https://github.com/google/re2/wiki/Syntax) regular expression. Each line matches at least one `--grep`. |
   | `--grep-v 'GET /health'` | An RE2 regular expression of the lines to leave out. Each line matches no `--grep-v`. |
   | `-i` | Ignores case in `--grep` and `--grep-v`. `(?i)` at the start of one expression ignores case in that expression only. |
   | `--since 24h` | The start, as a duration or an RFC 3339 time. Without the option, 30 days ago, or the start of the oldest change of `--change`. |
   | `--json` | Prints each line as one JSON object. |

8. Copy files to a location of a project, named as `<team>/<project>`. A location is a file store or a media bucket, such as `images` or `media@main`:

   ```bash
   deployyy files ls --project acme/shop
   deployyy files ls images:storage/app --project acme/shop
   deployyy files upload ./beeld images:storage/app/beeld --project acme/shop
   deployyy files download images:storage/app/beeld ./beeld --project acme/shop
   AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=… deployyy files upload --from-s3 shop-media/pub/media media@main:pub/media \
     --s3-endpoint https://s3.gra.io.cloud.ovh.net --s3-region gra --project acme/shop
   ```

   The CLI starts a transfer, a Change of the project, and copies with [rclone](https://rclone.org) `v1.75.2`, which it installs in its cache after a check of the SHA-256 of the release. rclone copies 16 files at a time and retries a failed file. A second run copies only new and changed files, by size and change time. The CLI ends the transfer after the copy, also after Ctrl-C. The keys of a transfer expire after one day.

   | Option | Use |
   | --- | --- |
   | `--from deploy@shop.example.com:/var/www/storage/app/beeld` | Copies from a server over your own SSH. The CLI places rclone and the keys of the transfer in a temporary folder on the server, runs the copy there, and removes the folder. The server needs no CLI. |
   | `--from-s3 shop-media/pub/media` | Copies from a bucket and a path of an S3 store. The CLI reads the keys of the store from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` and starts the transfer with them. Deployyy runs the copy next to the location and deletes the keys at the end. The CLI prints the progress until the copy ends. Ctrl-C stops the copy. The store answers on port 443. |
   | `--s3-endpoint https://s3.gra.io.cloud.ovh.net` | The endpoint of the S3 store of `--from-s3`. Without the option, AWS. |
   | `--s3-region gra` | The region of the S3 store of `--from-s3`. |
   | `--prepare` | Prints the commands for a server that you reach in another way. The first argument is the path on that server. |
   | `--delete` | Deletes each file at the target that the source lacks. |
   | `--transfers 16` | The files that rclone copies at the same time. |
   | `--checkers 32` | The files that rclone compares at the same time. |

   Upload a file to the Files area of a project:

   ```bash
   deployyy files upload backup.sql.gz --project acme/shop --path imports
   ```

   The CLI uploads the file in parts, 4 parts at a time, and prints the ID of the stored file. The same command after a broken connection sends only the parts that the store does not hold. Without a terminal, the CLI prints one progress line per part, so a log of a background upload stays readable:

   ```bash
   nohup deployyy files upload backup.sql.gz --project acme/shop --path imports > upload.log 2>&1 &
   ```

9. Import a database file into the running database of an environment:

   ```bash
   deployyy database import backup.sql.gz --environment acme/shop/laravel/preview-1 --into-running
   ```

   A local file goes to the folder `imports` of the Files area first. Any other argument names a stored file by its path in the Files area, such as `imports/backup.sql.gz`. The CLI imports into the database service of the environment, prints each step of the import and exits with 1 when the import fails. When the import asks for the values of the imported data, the CLI sends each `-v` value that the import asks for, and asks for each other value on the terminal. The CLI prints the address of the import in the console, and each sentence of a step that waits, such as `Owner approval required`. An import that waits for an approval prints the command that approves it.

   | Option | Use |
   | --- | --- |
   | `--into-running` | Loads into the running database server. Each database of the file is replaced, and each other database stays. A snapshot of the database disk before the load is the rollback. Without the option, the import fills a new database server and switches to it. |
   | `--database shop_9999` | The database that a file without database names loads into. Without the option, the main database of the app. |
   | `--no-snapshot` | Loads without the snapshot of the database disk before the load. Nothing undoes the import then. |
   | `--freeze` | Stops the processes and shows the maintenance page while the data moves. |
   | `-v APP_KEY=base64:…` | A value of the imported data, such as the key that encrypts it. |
   | `--service db` | The database service of an environment with more than one. |

## Updates

Each command starts `deployyy update` in the background, at most one time each day. `deployyy update` replaces the program with the newest [release](https://github.com/ho-nl/deployyy/releases) and refuses a download with a wrong SHA-256 checksum.

## Sign-in

`deployyy login` registers the CLI as a client at the sign-in service of Deployyy and saves a refresh token in `~/.config/deployyy/accounts.json`. `deployyy logout` revokes the token and deletes the client.

| Variable         | Use                                                                     |
| ---------------- | ----------------------------------------------------------------------- |
| `DEPLOYYY_TOKEN` | An access token that the CLI sends in place of the saved sign-in.       |
| `DEPLOYYY_API`   | The origin of another console, such as `http://localhost:3000`.         |

## Development

```bash
cd cli
go test ./...
go run . graphql '{ viewer { preferredLoginName } }'
```

[`cli_test.go`](cli_test.go) runs sign-in, `environments`, `graphql`, `shell`, `logs`, `files upload`, `database import` and `update` against a stub of the console, the sign-in service, the terminal service, the object store, the release server and the rclone downloads.

A tag `v<version>` on `main` starts [`cli.yml`](../.github/workflows/cli.yml). The workflow publishes the programs for macOS and Linux with `SHA256SUMS` as a GitHub release. Each GitHub release of this repository is a release of the CLI: [`install.sh`](../install.sh) and `deployyy update` install the newest one.
