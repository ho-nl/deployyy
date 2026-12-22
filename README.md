# deployyy

Dockerfile recipes for Magento 2, Next.js, GraphCommerce, Laravel and Node.js projects
on [Deployyy](https://www.deployyy.com). The hosted build of Deployyy
(deployyy-operator [`internal/build`](https://github.com/ho-nl/deployyy-operator/tree/main/internal/build))
builds each project with the recipe of its release line. A team that builds
in its own CI follows deployyy-operator
[`docs/MANUAL-BUILDS.md`](https://github.com/ho-nl/deployyy-operator/blob/main/docs/MANUAL-BUILDS.md).

## Configuration

Your repository holds no Deployyy configuration file. Project settings live
in the Deployyy console.

- **Release line**: read from `composer.json`.
- **Service stack**: database, search, queue and cache are project settings.
- **PHP version**: the release line's default unless you choose another
  supported version in the console. Defaults: 2.4.6 uses 8.2, 2.4.7 uses 8.3,
  2.4.8, 2.4.9 and Mage-OS 3 use 8.4.
  - The environment keeps its current release until the build of the new
    version exists.
  - PHP 8.5 builds on 2.4.9 and Mage-OS 3. The console offers 8.5 after its
    live trial.
  - A repository `Dockerfile` receives the version as build argument
    `PHP_VERSION`.
- **Static-content locales**: the build locales of the project. Default:
  `en_US`.
- **Build variables**: the platform team keeps them in
  `build-secrets-<repository>`. Every value is in the BuildKit secret
  `build-env`. A repository `Dockerfile` reads it with
  `RUN --mount=type=secret,id=build-env`.

These values reach the build only. The running application reads its
variables from Deployyy: Environment variables in the console.

To change a setting the console does not offer, contact Deployyy support.

### Application in a subfolder

The application can live in a folder, such as `src` or `apps/web`. The
project's root directory names that folder.

- If the repository root holds no application, connecting the repository
  sets the root directory to the subfolder that holds one.
- The build reads `composer.json`, `composer.lock`, `package.json`, `.nvmrc`,
  `.node-version`, `Dockerfile`, `.platform/`, the patch folders and the
  Varnish VCL files from that folder.
- The folder is the Docker build context. Files outside it do not reach the
  image.
- In this README, "the root of your repository" means the application
  folder.

The folder must be a relative path inside the repository. It cannot start
with `/`, contain `.` or `..`, or be a symbolic link. It must exist in the
commit being built. Otherwise the build fails with the broken rule. An empty
value means the repository root.

### Several applications in one repository

One repository can hold several applications, each in its own folder. An
example: Magento in `magento` and its GraphCommerce storefront in
`storefront`. Each application is a separate Deployyy project with its own
folder, and builds and deploys on its own.

- **A push builds only changed applications.** If a push changes nothing in a
  folder, the new commit's tags point at the previous release. The folder is
  the whole build context, so the image is identical.
- **Files at the repository root**, such as a lockfile or `.github`, are
  outside every folder and trigger no build. An application that needs them
  must use the repository root as its folder.
- **A storefront pairs with the Magento application** of the same repository,
  per branch.

### Varnish VCL (Magento)

The page cache uses the Deployyy VCL. To change it, commit one of these files
to the root of your repository:

- `varnish-snippet.vcl` is added to the Deployyy VCL. A `sub vcl_recv { … }`
  in it runs first, then continues into the Deployyy `vcl_recv`.
- `varnish.vcl` replaces the Deployyy VCL. Use backend host `magento-web`,
  port `8080`. The purge ACL must allow `10.0.0.0/8`, `172.16.0.0/12` and
  `192.168.0.0/16`.

The recipes copy the file into the image. An environment compiles the VCL
from the release it runs, with the same Varnish version. A VCL that fails to
compile is not used. The previous VCL keeps serving, and the console shows
the compile error.

The recipes add no Varnish or GraphQL module to your project. A caching
module, if you need one, goes in your `composer.json`.

### nginx (Magento, Mage-OS, Laravel)

1. Put a file in `.platform/nginx/` of your application, for example
   `.platform/nginx/resize.conf` for a PHP script next to `index.php`:

   ```nginx
   location = /r.php {
       fastcgi_pass fastcgi_backend;
       fastcgi_param SCRIPT_FILENAME $document_root/r.php;
       fastcgi_param HTTPS $fastcgi_https;
       include fastcgi_params;
       include /etc/nginx/deployyy/fastcgi*.conf;
   }
   ```

2. Push. The build adds each `.platform/nginx/*.conf` at the top of the
   `server` block of the recipe and runs `nginx -t`. A file that fails the
   test fails the build.

A regular expression location in your file comes before the locations of the
recipe, so nginx matches it first.

### Visitor address

Each request to a process holds the visitor address in `X-Real-IP` and as
the one value of `X-Forwarded-For`. The gateway replaces the values that a
visitor sends. PHP of Magento, Mage-OS and Laravel reads the same address in
`REMOTE_ADDR`.

```ts
const visitor = request.headers.get('x-real-ip')
```

## How the build works

1. **Release line.** The build reads the release line from
   `composer.json`. For example, `mage-os/product-community-edition: 3.*` maps
   to `mageos-3`. The match is on the Mage-OS major version.
2. **Recipe.** The build uses the recipe for that line from
   [`recipes/`](recipes/): a Dockerfile plus `.platform/` support files.
   Recipe updates apply to your project on its next build.
3. **Your own files.** A `Dockerfile` in your repository replaces the recipe
   Dockerfile. A file in your `.platform/` directory replaces only the recipe
   file with the same name.
4. **Patches.** Put [vaimo/composer-patches](https://github.com/vaimo/composer-patches)
   files in a patch folder: `patches/`, or each folder that
   `extra.patches-search` of `composer.json` names. Declare each one in
   `extra.patches` of `composer.json`:

   ```json
   "extra": {
       "patches": {
           "mage-os/magento2-base": {
               "What the patch fixes": "patches/the-fix.patch"
           }
       }
   }
   ```

   The recipe copies the patch folders, the `extra.patches-file` files and the
   local `extra.patches` sources into the build before `composer install`, so
   the plugin applies them. After the install, `.platform/check-patches.php`
   fails the build for every `*.patch` file in a patch folder that is not in
   the installed code.

   The `extra.patches-search` folder scan skips a patch whose header names no
   installed package. It also skips every patch for a branch install such as
   `dev-main`, unless the header has `@version *`. `check-patches.php` then
   fails the build for those patches. Declare such a patch in `extra.patches`.

   Add `@skip` to the header of a patch file that must not be applied.

### Images

The build builds each container target of the recipe and pushes one image per
role to `<image source>/<role>:<sha7>-<key8>`. `<key8>` is the build key of the
build inputs.

| Recipe | Role `app` | Other roles |
|---|---|---|
| `magento`, `laravel` | target `php-fpm`, label `app.deployyy.php` | `nginx`: target `nginx` |
| `nextjs` | target `runtime` | `cache-seed`: target `cache-seed`, optional |
| `node` | target `runtime` | none |

### FastBoot (Magento)

When your project installs
[`graphcommerce/magento-fast-boot`](https://github.com/graphcommerce-org/magento2-GraphCommerce_FastBoot),
the recipes switch it on:

- The web container runs `bin/magento fastboot:prepare` before PHP-FPM starts.
  If it fails, FastBoot fills its caches on the first requests.
- PHP-FPM preloads the classes listed in `preload-classes.txt` at the root of
  your repository. Without that file, nothing is preloaded. A dev box never
  preloads, because its code changes.

To make the list, copy `var/cache/preload/classes.txt` from a running web
container after it has served real traffic, and commit it as
`preload-classes.txt`. Refresh it when the classes your shop uses change.

## Recipes

| Line | Directory | PHP | Status |
|---|---|---|---|
| `mageos-3` | [`recipes/magento/`](recipes/magento/) | 8.4, 8.5 not validated | Validated live on 3.2.0 and 3.4.0 with PHP 8.4 |
| `mageos-4`, Magento core 2.4.9 | [`recipes/magento/`](recipes/magento/) | 8.4, 8.5 not validated | Not validated live. |
| `magento-2.4.9` | [`recipes/magento/`](recipes/magento/) | 8.4, 8.5 not validated | Image builds and starts. Not validated live. |
| `magento-2.4.8` | [`recipes/magento/`](recipes/magento/) | 8.4 | Image builds and starts. Not validated live. |
| `magento-2.4.7` | [`recipes/magento/`](recipes/magento/) | 8.3 | Image builds and starts. Not validated live. |
| `magento-2.4.6` | [`recipes/magento/`](recipes/magento/) | 8.2 | Image builds and starts. Not validated live. |
| Next.js, GraphCommerce | [`recipes/nextjs/`](recipes/nextjs/) | Node 20, 22, 24 | Validated locally on Next 14, 15 and 16. Not validated live. |
| Laravel | [`recipes/laravel/`](recipes/laravel/) | 8.2 to 8.4 | See [Laravel](#laravel). |
| Node.js | [`recipes/node/`](recipes/node/) | Node 22, 24 | Validated locally on a pnpm workspace package with Node 24. Not validated live. |

The Magento Open Source and Mage-OS lines share one recipe. The recipe handles these known
problems:

- **Cache types** come from the installed modules, every `etc/cache.xml`, not
  from the Magento version. Magento disables a cache type that is missing
  from `env.php`, without a warning.
- **`queue_poison_pill`** has no primary key in core. MySQL Group Replication
  refuses writes to such a table, and `setup:upgrade` writes to it.
  MariaDB and single-node MySQL accept the table. Build argument
  `PLATFORM_QUEUE_POISON_PILL_PK=1` adds the module
  `Deployyy_QueuePoisonPillPk`, unless a module in your project declares the
  key. The next `setup:upgrade` then adds the key. The hosted build does not
  set this argument.
- **Patches**: `patches/` is in the build before `composer install`. A patch
  file that is not in the installed code fails the build, see step 4 above.
- **Minification**: the build records whether it deployed minified JS and CSS
  in `app/etc/static_build.php`. `env.php` sets runtime minification to match,
  so database settings cannot request files missing from the image.

**Services.** `env.php` reads each service by its generic name. A service's
variables start with its name. The default services are `db`, `search`,
`session`, `cache`, `queue` and `media`. The recipe reads:

- `DB_HOST`, `DB_PORT`, `DB_NAME`, `DB_USER`, `DB_PASSWORD`
- `SEARCH_HOST`, `SEARCH_PORT`
- `SESSION_HOST`, `SESSION_PORT`
- `CACHE_HOST`, `CACHE_PORT`
- `QUEUE_HOST`, `QUEUE_PORT`, `QUEUE_USER`, `QUEUE_PASSWORD`, `QUEUE_VHOST`
- `MEDIA_BUCKET`, `MEDIA_ENDPOINT`, `MEDIA_REGION`, `MEDIA_ACCESS_KEY_ID`,
  `MEDIA_SECRET_ACCESS_KEY`

The queue and the media bucket are optional. Without `QUEUE_HOST`, Magento
uses its MySQL queue. Without `MEDIA_BUCKET`, Magento keeps files on local
storage.

**Tools.** The image holds the `mysql` client and
[n98-magerun2](https://github.com/netz98/n98-magerun2) 10.2.0. Both reach the
database of the environment in a shell:

```bash
echo "n98-magerun2 db:query 'SELECT increment_id, status FROM sales_order ORDER BY entity_id DESC LIMIT 5'" | deployyy shell acme/shop/magento/main
```

**`env.php` is the platform's.** A repository cannot bring its own. The build
installs the recipe's `env.php` at `.platform/env.php`, replacing a committed
one with a warning to delete it. A repository with its own `Dockerfile` must copy
`.platform/env.php` to `/var/www/html/app/etc/env.php`; the build fails when the
image's `env.php` differs. Set shop configuration
that differs per environment as a `CONFIG__…` variable instead, for example
`CONFIG__DEFAULT__SMTP__CONFIGURATION_OPTION__HOST`: Magento reads these like an
`env.php` setting and locks the field in the admin. A changed variable needs no
`app:config:import`. Configuration that is the same everywhere belongs in
`app/etc/config.php`.

The platform sets these paths as `CONFIG__…` variables, and its value replaces
a project variable of the same path: the base URLs of every scope,
`web/url/redirect_to_base`, the admin URL, the search host and port, the page
cache (`system/full_page_cache/caching_application`) and, below production, the
cookie domain and the static and media base URLs. A store or website code with
a capital letter or `__` cannot be named by a variable; its base URLs stay in
`env.php`'s `system` section.

**Configuration check.** The recipes disable a Magento safety check: the
plugin `configHash` (`Magento\Deploy\Model\Plugin\ConfigChangeDetector`, on
`Magento\Framework\App\FrontControllerInterface` in `Magento_Deploy`'s
`etc/di.xml`). With it, every page, GraphQL and REST request answers 500 "The
configuration file has changed" while the configuration in `app/etc` differs
from the last `app:config:import`. The build adds the module
`Deployyy_Platform` (`.platform/platform-module.php`), fails when the
plugin still runs in a compiled area, and labels the image
`app.deployyy.config-check=off`. On that label the platform imports a
release that changes only configuration while the previous release keeps
serving, with no maintenance page. This is safe on the platform because:

- each process reads its own `config.php` and `env.php` `system` values and
  its `CONFIG__` variables, which override the database at runtime;
- the cache key prefix is a digest of that configuration, so two releases
  never share cached configuration;
- the platform runs `app:config:import` for every release that changes the
  configuration, while the previous release serves, and reports a failed
  import on the deployment.

The remaining gap: a store, website or theme that is new in `config.php` is
missing from the database until the import has run, and one removed from
`config.php` is gone from the database for the previous release from then on. Cron, consumers and `bin/magento` commands never ran this
check. `app:config:status` and `config:set` still compare the hashes.

A release line without a recipe fails the build, with the list of supported
lines. Adobe Commerce has no recipe. For Adobe Commerce, add your own `Dockerfile`.

## PHP configuration

The Magento, Mage-OS and Laravel images are
[thecodingmachine/php](https://github.com/thecodingmachine/docker-images-php/tree/v5)
v5 images. Set these variables of the image as Deployyy variables:

| Variable | Phase | Example |
|---|---|---|
| `PHP_EXTENSION_<NAME>` | Build, Runtime | `PHP_EXTENSION_IMAGICK=1`, `PHP_EXTENSION_GD=0` |
| `PHP_INI_<SETTING>` | Build, Runtime | `PHP_INI_MAX_EXECUTION_TIME=60`, `PHP_INI_OPCACHE__ENABLE=1` |
| `TEMPLATE_PHP_INI` | Runtime | `production` or `development` |
| `LOCALES` | Runtime | `nl_NL.UTF-8 de_DE.UTF-8` |
| `COMPOSER_VERSION` | Build | `2.7.9` or `2.2` |

- **Build**: each build step that runs PHP or composer reads the `PHP_*` and
  `COMPOSER_VERSION` variables of the phase Build.
- **Runtime**: each process, release step and shell starts through the image
  entrypoint ([`php-entrypoint.sh`](recipes/magento/platform/php-entrypoint.sh)
  on Magento and Mage-OS) and reads the variables of the phase Runtime.
- **Extensions of `composer.json`**: the build turns on each extension that
  `composer.json` or a package in `composer.lock` requires, such as
  `ext-imagick`, when the image has it. The build log names them on the line
  `PHP extensions turned on for composer.json`. `PHP_EXTENSION_<NAME>=0`
  turns one off.

Deployyy refuses the variables of the image that a Deployyy feature replaces,
such as `CRON_*` and `PHP_FPM_PM_*`: see deployyy-operator
[`docs/VARIABLES.md`](https://github.com/ho-nl/deployyy-operator/blob/main/docs/VARIABLES.md#php-image-variables).

## Logs

The module `Deployyy_Platform` writes each record of Magento's logger as one
JSON line to stderr, in place of the files in `var/log`: the Logs page and
`deployyy logs` show it. The level is `debug` with `dev/debug/debug_logging`,
else `info`. A handler of type `Magento\Framework\Logger\Handler\Base` or a
subclass, such as the cron log of `Magento_Cron` or the logs of
`adyen/module-payment`, writes to stderr too, at the level of that handler. A
project with `graycore/magento2-stdlogging` keeps that module for Magento's
logger.

Laravel writes to stderr with `LOG_CHANNEL=stderr`, a value of the recipe.

## Traces

Each PHP-FPM request of a Magento, Mage-OS or Laravel image on PHP 8.2 or later
is one span, a child of the `traceparent` of the request. The SDK sends the
spans to the collector of the platform. The platform sets these variables on
each process:

| Variable | Value |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | the OTLP/HTTP endpoint of the collector |
| `OTEL_TRACES_SAMPLER` | `parentbased_always_off`: a process records a request with a sampled `traceparent`, such as each request through the gateway. A health check of the kubelet has none. |
| `OTEL_SERVICE_NAME` | the name of the process, such as `magento-web` |

The spans of a request:

- the request, with `url.path` and `http.response.status_code`, named by its
  method and its route: `GET catalog_category_view`, or `POST graphql
  productDetail` with `graphql.operation.name`, `graphql.operation.type` and
  an event `graphql.error` for each error of the response;
- each call of Guzzle or of a PSR-18 client;
- with Laravel, each query, each Eloquent call, each queue job and each
  command, and each Redis command of `Illuminate\Redis\Connections\Connection`
  ([`otel-laravel.php`](recipes/laravel/platform/otel-laravel.php), at most 300);
- with Magento ([`otel-magento.php`](recipes/magento/platform/otel-magento.php)):
  each SQL statement (at most 500), each Redis command of `Credis_Client`
  (at most 300), each OpenSearch call (at most 50), each GraphQL resolver (at
  most 3 per field and 200 in total), and each event, observer and template
  that takes 5 ms or longer (at most 100). A SQL statement of 1 ms or longer
  holds the calls that led to it in `code.stacktrace`, the innermost first (at
  most 50 statements of 50 calls). The request span counts each of
  them in `magento.<kind>.count` and sums their time in
  `magento.<kind>.duration_ms`.

A log line of a PSR-3 logger, such as Monolog, holds `trace_id` and `span_id`
in its context.

The image installs [`.platform/otel-composer.json`](recipes/magento/platform/otel-composer.json)
in `/usr/local/lib/deployyy/otel`, and its
[`otel-bootstrap.php`](recipes/magento/platform/otel-bootstrap.php) runs before each
request. Its classes load after those of the application, so the application
keeps its own version of each package. The build resolves the bundle against
the `open-telemetry/*` versions of the application, such as `open-telemetry/api`
of `elastic/transport`. An application that requires `open-telemetry/sdk` gets
no bundle and configures OpenTelemetry itself.

| Variable | Image value |
|---|---|
| `OTEL_EXPORTER_OTLP_TIMEOUT` | `1000` (milliseconds) |
| `OTEL_PHP_DISABLED_INSTRUMENTATIONS` | none; `pdo,guzzle` turns those off |

## Profiles

[Excimer](https://www.mediawiki.org/wiki/Excimer) samples the CPU time of each
traced PHP-FPM request every 10 ms. At the end of the request,
[`otel-bootstrap.php`](recipes/magento/platform/otel-bootstrap.php) sends the
samples as a `process_cpu` profile to `PYROSCOPE_SERVER_ADDRESS`, a value of the
recipe, with the label `span_id` on each sample and the series labels
`service_name` (`<namespace>/php-requests`), `namespace`, `pod` and `route`, the name of
the request span, such as `GET graphql ProductPage2`. The request
span holds `pyroscope.profile.id`, so Grafana shows the flame graph of that
request in the details of the span. A request with less than 10 ms of CPU time
has no profile. Leave the variable empty to send no profiles.

A second Excimer profiler samples the call stack of each traced request each
millisecond of the wall clock. A request of 200 ms or longer stores the result
on its span as `deployyy.frames`: the functions over time, with a block
`Waiting` for the time that PHP spends in a blocking call, such as a database
query or an HTTP call. The performance view of a request in the console draws
these frames.

## Unprivileged images

Images from `recipes/magento`, `recipes/nextjs` and `recipes/node` run as a non-root user,
without `sudo` and without extra Linux capabilities. Details:
[`docs/PSS-RESTRICTED.md`](docs/PSS-RESTRICTED.md).

## Next.js and GraphCommerce

The build makes two images:

- the app: the Next.js
  [standalone server](https://nextjs.org/docs/app/api-reference/config/next-config-js/output),
  `node server.js` on port 3000.
- the cache seed: the pages `next build` prerendered. They are loaded into the
  shared page cache before the release serves traffic, so first visitors get
  cached pages.

Requirements:

- A `build` script in `package.json`, or `next` as a dependency.
- A route that returns HTTP 200 on `GET /api/health`, or another health path
  set in the project settings. A release serves traffic only after its health
  path returns 200. The build logs a warning when `/api/health` is missing.
- Node 20, 22 or 24, from `.nvmrc`, `.node-version` or `engines.node`.
  Default: 22. The build argument `NODE_VERSION` of the app sets another
  version, such as 26. The package manager follows your lockfile: npm, Yarn or pnpm.

An app in a folder of a pnpm, Yarn or npm workspace, such as `apps/web`, sets
that folder as its root directory. The build installs at the root of the
workspace and runs the `build` script in `apps/web`. The build sets
`outputFileTracingRoot` to the root of the workspace if you set none, and the
image starts `apps/web/server.js`. Node follows `.nvmrc` or `engines.node` of
`apps/web`, else of the root of the workspace.

The image serves the `/_next/static` files of the last 5 builds of the branch,
so a browser tab of an earlier build loads its JavaScript after a release.

Every variable and secret is available to `next build` and, at runtime, to
the server in `process.env`. As on Vercel, only `NEXT_PUBLIC_*` values end up
in the browser bundle.

### Traces

Each request of the Next.js server is one span of the instrumentation
`next.js`, named by its method and its route, such as `GET /products/[slug]`,
a child of the `traceparent` of the request. Each `fetch` and each `http`
call of the server is a child span. A call to an address inside the platform,
a host name without a dot or under `.svc`, carries the `traceparent`, so the
PHP request of a Magento backend continues the trace. A call to another host
carries no `traceparent`. A GraphQL call is named as the PHP request that
answers it, such as `GET graphql CategoryPage`, with
`graphql.operation.name` and `graphql.operation.type`. A GraphQL request to
the server is named by its operation, such as `POST graphql CategoryPage`: the
SDK reads the operation from the URL or from a body of at most 1 MB. A GraphQL
subscription is no request. The variables of the
platform are in [Traces](#traces).

The build bundles [`otel.mjs`](recipes/nextjs/platform/otel.mjs), which
calls `registerOTel` of [`@vercel/otel`](https://github.com/vercel/otel),
with the packages of
[`otel-package.json`](recipes/nextjs/platform/otel-package.json) into one file
of the image. [`inject-instrumentation.mjs`](recipes/nextjs/platform/inject-instrumentation.mjs)
writes the instrumentation file of Next.js, which loads that file. Your own
`instrumentation.ts` or `.js` stays: the build renames it to
`instrumentation.project.ts`, and its `register()` and its other exports run
as before. A project that depends on `@vercel/otel` or an
`@opentelemetry/sdk-*` package gets no instrumentation file and configures
OpenTelemetry itself.

### Magento backend for a storefront

A GraphCommerce storefront paired with a Magento project builds against one
Magento environment. The build picks the first that exists:

1. The Magento environment of the same branch.
2. The environment of the branch your pull request merges into, and so on up
   to the main branch.
3. The Magento project's main branch.

The build sets that environment's endpoint as `GC_MAGENTO_ENDPOINT`. That
value overrides `magentoEndpoint` in `graphcommerce.config.js`. Before
building, the build checks that the endpoint returns a GraphQL response.

Storefront environments of one commit that pair with one Magento environment
run one build. A storefront environment on another Magento environment runs a
build of its own. A `GC_*` or `NEXT_PUBLIC_*` variable with another value per
environment also makes a build per environment.

### Shared page cache

Your project needs no cache code or cache configuration. The build wraps
your `next.config` (`.js`, `.mjs`, `.ts` or `.mts`) and adds:

- `cacheHandler`: [`recipes/nextjs/platform/cache-handler.mjs`](recipes/nextjs/platform/cache-handler.mjs).
  ISR pages and fetch results go to the shared cache storage at `CACHE_DIR`.
  One revalidation updates every instance. Without `CACHE_DIR`, for example
  in local development, each process has its own cache.
  A route of the Edge Runtime, such as `middleware.ts`, uses no cache.
- `cacheMaxMemorySize: 0`, so no instance keeps a stale copy in memory.
- `output: 'standalone'`, if you set no `output`.
- `outputFileTracingRoot`: the root of the workspace, for an app in a folder
  of a workspace that sets none.
- The commit as the build ID, if you set no `generateBuildId`.

Images from `/_next/image` are not in this cache. The content delivery
network caches them.

If your `next.config` sets its own `cacheHandler`, the build keeps it and logs
a warning. `output: 'export'` fails the build, because environments run a
Next.js server.

The shared cache is on or off per project in the console. Switching it needs no
new build: the operator adds or removes `CACHE_DIR` and the `/cache` storage and
restarts the environment, and the handler follows `CACHE_DIR`.

**A repository with its own `Dockerfile`** gets none of the above, so the shared
cache stores nothing until the build carries a handler. Add once, then build:

- `cacheHandler` pointing at a handler that writes to `process.env.CACHE_DIR`
  when it is set. Copy
  [`recipes/nextjs/platform/cache-handler.mjs`](recipes/nextjs/platform/cache-handler.mjs)
  next to your `next.config` and make sure it is in the standalone output.
- `cacheMaxMemorySize: 0`, so no instance serves a stale copy from memory.

A `Dockerfile` in your repository replaces the recipe. A file in `.platform/`
replaces the recipe file with the same name.

## Node.js

The recipe `node` builds each app with a `package.json` that no other recipe
builds, such as an HTTP server or an API. A `package.json` with `next` or a
`@graphcommerce/` package builds with the recipe `nextjs`.

1. Set the command that starts the server in `package.json`:

   ```json
   {
     "scripts": {
       "build": "tsc",
       "start": "node dist/main.js"
     }
   }
   ```

2. Listen on `PORT` (3000) of `HOSTNAME` (0.0.0.0):

   ```js
   server.listen(Number(process.env.PORT ?? 3000), "0.0.0.0")
   ```

3. Push.

The build installs the packages with the package manager of your lockfile:
npm, Yarn or pnpm. It runs the `build` script when `package.json` has one. A
`package.json` without a `start` script fails the build.

The image runs the `start` script with `exec` and the binaries of
`node_modules/.bin` on `PATH`, without a package manager in front, so the
server gets `SIGTERM`. Of a `start` script of several commands, such as
`a && b`, only the first runs. The image holds the `devDependencies` too.

A release serves traffic after the open port of the process answers. Set a
health path in the app settings, such as `/healthz`, to check a path that
answers HTTP 200.

An app in a folder of a pnpm, Yarn or npm workspace, such as `apps/api`, sets
that folder as its root directory. The build installs at the root of the
workspace, and runs the `build` and the `start` script in `apps/api`. Node
follows `.nvmrc` or `engines.node` of `apps/api`, else of the root of the
workspace: 22 or 24. Default: 22.

## Laravel

- **PHP**: from `require.php` in `composer.json`, 8.2 to 8.4.
- **Images**: `recipes/laravel` builds the targets `php-fpm` (role `app`) and
  `nginx` (role `nginx`), with your Vite or Mix assets if there is a
  `package.json`.
- **Own files**: a `Dockerfile` in your repository replaces the recipe. A file
  in `.platform/` replaces the recipe file with the same name.
- **Configuration**: environment variables set `DB_*`, `REDIS_*`, `APP_URL`,
  `APP_KEY`, mail and S3. Do not commit a `.env` file.
- **Migrations**: `php artisan migrate --force` runs before a release serves
  traffic, unless the project declares its own release commands. If a
  migration fails, the previous release keeps serving.
- **Schema dumps**: the image has the `mysql`, `mariadb` and `psql` clients,
  so `php artisan migrate` loads the dump of `php artisan schema:dump` into an
  empty database.
- **Web server**: nginx has the server block of the
  [Laravel deployment documentation](https://laravel.com/docs/deployment#nginx).
  Only `public/index.php` and the scripts of `.platform/nginx/*.conf` run.
  `robots.txt` and `favicon.ico` are a file in `public/` or a route.
