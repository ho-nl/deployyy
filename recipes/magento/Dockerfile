# syntax=docker/dockerfile:1.19
# PLATFORM BUILD RECIPE — Magento Open Source 2.4.6, 2.4.7, 2.4.8 and 2.4.9
# (lines magento-2.4.6 … magento-2.4.9) and Mage-OS 3 and 4 (lines mageos-3,
# mageos-4; Magento core 2.4.9). The hosted build (deployyy-operator
# internal/build) overlays it into a project checkout UNLESS the project ships
# its own Dockerfile (a repo-local Dockerfile wins wholesale; repo-local
# .platform/* files win per file).
#
# Build-args (the hosted build resolves them):
#   PHP_VERSION      — the line's default, 8.2 (2.4.6), 8.3 (2.4.7), 8.4 (2.4.8,
#                      2.4.9, Mage-OS), or the project's choice among the
#                      versions the line supports (8.5 on 2.4.9 and Mage-OS
#                      once the platform offers it).
#   PLATFORM_LOCALES — space-separated store-view locales for the DB-less
#                      static-content:deploy (en_US default).
#
# The known traps of these lines, and where each is handled:
#   - cache_types follow the INSTALLED modules, not the version: generated
#     from the vendor/app tree into app/etc/cache_types.php (below).
#   - queue_poison_pill has no primary key in core, which Group Replication
#     rejects: a platform module adds one when no module in the tree does
#     (below).
#   - composer-patches need the patch folders in the context BEFORE composer
#     install (below).
#   - runtime minification must match the baked artefacts: the build records
#     what static-content:deploy produced in app/etc/static_build.php and
#     env.php pins exactly that (below, and .platform/env.php).
ARG PHP_VERSION=8.4

# Stage 1: dependencies + compile + static content
# The directories of the composer.json path repositories and the patches of
# vaimo/composer-patches, for the dependency step: a change elsewhere in the
# code keeps the dependency layer.
FROM thecodingmachine/php:${PHP_VERSION}-v5-fpm-node22 AS dependency-sources
COPY . /tmp/src/
RUN php /tmp/src/.platform/path-repositories.php /tmp/src /tmp/dependency-sources \
    && cd /tmp/src && php .platform/check-patches.php copy /tmp/dependency-sources

FROM thecodingmachine/php:${PHP_VERSION}-v5-fpm-node22 AS builder
# Node.js tools print colour without a terminal; the build log keeps it.
ARG FORCE_COLOR=1

ENV PHP_EXTENSION_GD=1 PHP_EXTENSION_INTL=1 PHP_EXTENSION_OPCACHE=1 \
    PHP_EXTENSION_PDO_MYSQL=1 PHP_EXTENSION_BCMATH=1 PHP_EXTENSION_SOAP=1 \
    PHP_EXTENSION_SOCKETS=1 PHP_EXTENSION_SODIUM=1 PHP_EXTENSION_XSL=1 \
    PHP_EXTENSION_ZIP=1 PHP_EXTENSION_PCNTL=1 PHP_INI_MEMORY_LIMIT=4G
# A build installs each version that the code names. A security advisory, an
# abandoned package or the cooldown of a new release stops no build: the audit
# step prints the advisories as warnings.
ENV COMPOSER_NO_BLOCKING=1

COPY .platform/php-extensions.php .platform/php-build-env.sh /usr/local/lib/deployyy/
USER docker
COPY --chown=docker:docker composer.json composer.lock* /tmp/magento/
# The project's own patches (vaimo/composer-patches: patches/, the folders of
# `extra.patches-search`, `extra.patches-file` and local `extra.patches` sources) MUST be in
# the context BEFORE `composer install`. The plugin applies them during install, and a
# missing file is a SILENT no-op: every patch skipped, build green, unpatched image shipped
# (seen on the StyleSmuggler 0-day, Sansec 2026-09-05, where the guard lives in exactly
# such a patch).
COPY --from=dependency-sources --chown=docker:docker /tmp/dependency-sources/ /tmp/magento/
WORKDIR /tmp/magento
# The extensions that composer.json and composer.lock require: on in each PHP step
# (php-build-env.sh, with the PHP_* build variables) and in the image (php-entrypoint.sh).
RUN php /usr/local/lib/deployyy/php-extensions.php /tmp/php-extensions
# composer's credentials (auth.json content) arrive as the BuildKit secret composer-auth,
# exported as COMPOSER_AUTH for this step only: they are in no layer and no build cache,
# and a changed token (a hosted build gets a new GitHub token per build) does not change
# this step's cache key.
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    --mount=type=secret,id=composer-auth,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    if [ -s /run/secrets/composer-auth ]; then export COMPOSER_AUTH="$(cat /run/secrets/composer-auth)"; fi; \
    composer install --no-interaction --no-dev --prefer-dist --optimize-autoloader
# The security advisories of the locked packages, as warnings. The step never
# fails the build.
RUN composer audit --locked --no-dev --format=plain --abandoned=report --ignore-unreachable 2>&1 \
      | sed 's/^/WARNING: /' || true
COPY --chown=docker:docker . /tmp/magento/
# A checkout of the recipes in the build context is not part of the application.
RUN rm -rf /tmp/magento/.platform-recipes
# Fail the build for a patch that never reached the code. vaimo/composer-patches can skip
# a patch WITHOUT failing — a header naming no installed package, or the folder scan's
# implicit `@version >=0.0.0` against a branch install (dev-main) — and the build then
# says "Nothing to patch", stays green and ships the code unpatched (deployyy-operator
# #276). This checks the installed code itself: every *.patch in a patch folder must
# reverse cleanly in its target package, or the build stops naming the file.
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    php .platform/check-patches.php

# Platform modules. Each goes to app/code (Magento's own
# non-composer module path, loaded by app/etc/NonComposerComponentRegistration.php)
# and is enabled in app/etc/config.php, so the project's composer.lock is not touched.
# A module the project already has, or disabled on purpose in config.php, is left alone.
#
# Deployyy_QueuePoisonPillPk: core declares queue_poison_pill (Magento_MessageQueue)
#    with one column and NO primary key, in every 2.4.x release. Percona/MySQL Group
#    Replication rejects all DML on a table without a PK, and
#    Magento\MessageQueue\Setup\Recurring writes to it on every setup:upgrade and cache
#    flush. This module declares the id column + PRIMARY in declarative schema, so
#    setup:upgrade adds them (existing rows get ids). Added only when no module in the
#    tree already declares a primary key for the table.
COPY --chown=docker:docker <<'EOF' /tmp/platform-modules/QueuePoisonPillPk/registration.php
<?php
// Added by the deployyy platform build (recipes/magento/Dockerfile).
\Magento\Framework\Component\ComponentRegistrar::register(
    \Magento\Framework\Component\ComponentRegistrar::MODULE,
    'Deployyy_QueuePoisonPillPk',
    __DIR__
);
EOF
COPY --chown=docker:docker <<'EOF' /tmp/platform-modules/QueuePoisonPillPk/etc/module.xml
<?xml version="1.0"?>
<!-- Added by the deployyy platform build (recipes/magento/Dockerfile). -->
<config xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
        xsi:noNamespaceSchemaLocation="urn:magento:framework:Module/etc/module.xsd">
    <module name="Deployyy_QueuePoisonPillPk">
        <sequence>
            <module name="Magento_MessageQueue"/>
        </sequence>
    </module>
</config>
EOF
COPY --chown=docker:docker <<'EOF' /tmp/platform-modules/QueuePoisonPillPk/etc/db_schema.xml
<?xml version="1.0"?>
<!--
    Added by the deployyy platform build (recipes/magento/Dockerfile).
    queue_poison_pill needs a primary key under Group Replication (ERROR 3098 on any DML).
-->
<schema xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
        xsi:noNamespaceSchemaLocation="urn:magento:framework:Setup/Declaration/Schema/etc/schema.xsd">
    <table name="queue_poison_pill" resource="default" engine="innodb" comment="Sequence table for poison pill versions">
        <column xsi:type="int" name="id" unsigned="true" nullable="false" identity="true" comment="Entity ID"/>
        <constraint xsi:type="primary" referenceId="PRIMARY">
            <column name="id"/>
        </constraint>
    </table>
</schema>
EOF
COPY --chown=docker:docker <<'EOF' /tmp/platform-modules/QueuePoisonPillPk/etc/db_schema_whitelist.json
{
    "queue_poison_pill": {
        "column": {
            "id": true
        },
        "constraint": {
            "PRIMARY": true
        }
    }
}
EOF
# Opt-in (PLATFORM_QUEUE_POISON_PILL_PK=1): it changes the schema of the live
# database on the next setup:upgrade, so a project turns it on deliberately. Needed
# only on Group Replication (Percona); MariaDB and single-node MySQL accept the table.
ARG PLATFORM_QUEUE_POISON_PILL_PK=0
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    set -eu; \
    if [ "$PLATFORM_QUEUE_POISON_PILL_PK" != "1" ]; then \
      echo "queue_poison_pill primary key: off. Set build-arg PLATFORM_QUEUE_POISON_PILL_PK=1 to add Deployyy_QueuePoisonPillPk."; \
      rm -rf /tmp/platform-modules; exit 0; fi; \
    found=$(find vendor app/code -name db_schema.xml -print0 2>/dev/null \
      | xargs -0 -r php -r 'foreach (array_slice($argv, 1) as $f) { $x = @simplexml_load_file($f); if ($x && $x->xpath("//table[@name=\"queue_poison_pill\"]/constraint[@*[local-name()=\"type\"]=\"primary\"]")) echo "$f\n"; }'); \
    if [ -n "$found" ]; then \
      echo "queue_poison_pill: primary key declared in $found. Deployyy_QueuePoisonPillPk not added."; \
    else \
      mkdir -p app/code/Deployyy && cp -r /tmp/platform-modules/QueuePoisonPillPk app/code/Deployyy/QueuePoisonPillPk; \
      echo "queue_poison_pill: no primary key declared. Deployyy_QueuePoisonPillPk added."; \
    fi; \
    rm -rf /tmp/platform-modules
# Enable the platform modules in config.php. An explicit 0 in the project's config.php
# is the project's decision and stays. A config.php without a module list (a project
# that never ran module:enable) is left alone: Magento cannot compile it either way.
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    php -r '$f = "app/etc/config.php"; if (!is_file($f)) exit(0); $c = include $f; if (!isset($c["modules"])) exit(0); \
      foreach (["Deployyy_QueuePoisonPillPk" => "app/code/Deployyy/QueuePoisonPillPk"] as $m => $d) { \
        if (!is_dir($d)) continue; \
        if (array_key_exists($m, $c["modules"])) { fwrite(STDERR, "$m: kept at {$c["modules"][$m]} from config.php\n"); continue; } \
        $c["modules"][$m] = 1; fwrite(STDERR, "$m: enabled\n"); } \
      file_put_contents($f, "<?php\nreturn " . var_export($c, true) . ";\n");'

# Ensure app/etc/config.php defines default store scopes — static-content:deploy
# needs a default website at build time (no DB). Injected only if absent.
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    php -r '$f="app/etc/config.php"; $c=file_exists($f)?(include $f):[]; if(empty($c["scopes"]["websites"])){ $c["scopes"]=["websites"=>["base"=>["website_id"=>"1","code"=>"base","name"=>"Main Website","sort_order"=>"0","default_group_id"=>"1","is_default"=>"1"]],"groups"=>["1"=>["group_id"=>"1","website_id"=>"1","name"=>"Main Website Store","root_category_id"=>"2","default_store_id"=>"1"]],"stores"=>["default"=>["store_id"=>"1","code"=>"default","website_id"=>"1","group_id"=>"1","name"=>"Default Store View","sort_order"=>"0","is_active"=>"1"]]]; file_put_contents($f,"<?php\nreturn ".var_export($c,true).";\n"); fwrite(STDERR,"default scopes injected\n"); }'
# Bake the authoritative list of cache types this codebase declares.
#
# A cache type that is ABSENT from env.php's `cache_types` is DISABLED — Magento's
# Framework\App\Cache\State::isEnabled() returns false for a missing key, silently. The list
# varies by version AND edition AND installed third-party modules (CE 2.4.6 = 14 types,
# CE 2.4.7 = 15, Adobe Commerce 2.4.7 = 18, CE 2.4.9 with Algolia = 16 through its
# algolia_indexer), so it is generated from the tree.
# env.php reads the generated app/etc/cache_types.php.
RUN set -eu; \
    find vendor app -path '*/etc/cache.xml' -print0 2>/dev/null \
      | xargs -0 -r grep -ho '<type name="[a-z_]*"' \
      | sed 's/.*name="//;s/"//' | sort -u > /tmp/cache_types.txt; \
    test -s /tmp/cache_types.txt || { echo "FATAL: no etc/cache.xml declares a cache type. Check the composer install output above."; exit 1; }; \
    { echo "<?php"; \
      echo "// GENERATED AT BUILD TIME by the platform Dockerfile — do not edit."; \
      echo "// Every cache type this codebase declares; a type missing here is DISABLED."; \
      echo "return ["; \
      sed 's/^/    "/; s/$/",/' /tmp/cache_types.txt; \
      echo "];"; } > app/etc/cache_types.php; \
    echo "Cache types: $(wc -l < /tmp/cache_types.txt), $(tr '\n' ' ' < /tmp/cache_types.txt)"
# The module Deployyy_Platform (.platform/platform-module.php): the plugin configHash
# is off, so web pods of the previous configuration keep serving after
# app:config:import (README, "Configuration check"), and the log goes to stderr
# (README, "Logs"). The runtime stage verifies the compiled plugin lists.
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    php .platform/platform-module.php install
# Static content must be deployed for EVERY locale the store views use. The build is
# DB-less, so Magento cannot discover the locales itself — they come from
# PLATFORM_LOCALES and must be KEPT IN SYNC WITH THE STORE VIEWS. Too few locales does not
# fail the build or a page render: the other store views return HTTP 200 while every
# CSS/JS asset they reference 404s. Verify per-locale assets over HTTP.
ARG PLATFORM_LOCALES="en_US"
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    php bin/magento setup:di:compile \
    && php bin/magento setup:static-content:deploy -f -j"$(nproc)" ${PLATFORM_LOCALES} \
    && rm -rf var/cache var/page_cache var/generation
# Record what static-content:deploy actually baked, for env.php.
#
# In production mode Magento never regenerates static artefacts at runtime, so the
# runtime minification settings must describe the files in the image. The build is
# DB-less: static-content:deploy used config.php's `system` values or the config.xml
# defaults (off). A database imported later can say otherwise; env.php pins what is here.
#   js  — minified iff the deploy wrote requirejs-min-resolver.min.js (Magento writes it
#         only with dev/js/minify_files on).
#   css — minified iff a theme's styles-m.min.css exists (Magento/luma and Magento/blank
#         both have styles-m; with minification off only styles-m.css exists).
#   html — always 0: minified templates go to var/view_preprocessed, which is not in the
#         runtime image (var/ is an emptyDir).
RUN set -eu; \
    js=0; css=0; \
    if [ -n "$(find pub/static/frontend -name requirejs-min-resolver.min.js -print -quit)" ]; then js=1; fi; \
    if [ -n "$(find pub/static/frontend -name styles-m.min.css -print -quit)" ]; then css=1; fi; \
    printf '<?php\n// GENERATED AT BUILD TIME by the platform Dockerfile — do not edit.\n// What static-content:deploy baked into this image; env.php pins runtime config to it.\nreturn ["js" => "%s", "css" => "%s", "html" => "0"];\n' "$js" "$css" > app/etc/static_build.php; \
    echo "static build: js minified=$js css minified=$css html minified=0"
# WORKAROUND — guarantee the adminhtml JS translation dictionary exists. The DB-less
# static-content:deploy never writes js-translation.json for adminhtml, so the admin 404s
# on it (requirejs 'text!js-translation.json'). The generator
# (Magento\Deploy\Service\DeployTranslationsDictionary::deploy()) needs the `translation`
# table (Json\PreProcessor::process() calls translate->loadData()) and only logs its
# failure; the same deploy with a database attached writes the file. An empty dictionary
# is correct for an en_US admin; a non-English admin loses its JS translations until the
# platform has a DB-backed deploy.
RUN set -eu; for d in pub/static/adminhtml/*/*/*/; do \
      [ -d "$d" ] || continue; \
      [ -e "$d/js-translation.json" ] || { printf '{}' > "$d/js-translation.json"; echo "seeded empty js-translation.json in $d"; }; \
    done
# Sample data's own stylesheet, baked into pub/media like the rest of its media.
#
# Magento_ThemeSampleData writes pub/media/styles.css DURING setup:install (HeadStyle::add,
# its comment header stripped) and links every page to it through design/head/includes
# ({{MEDIA_URL}}styles.css) — the Luma homepage and the sample content blocks are styled
# by nothing else. A store whose media is a bucket only has the file if that one install
# put it there: a store copied from another (a project born from a template) inherits the
# link in its database and gets the file only from the source's bucket, and the Mage-OS
# template's bucket did not carry it (2026-10-03: /media/styles.css 404 on the template
# and on every project copied from it, the homepage half unstyled). Baked, it reaches the
# bucket through the same remote-storage:sync that carries the sample-data media. Written
# only when absent. (A fresh setup:install appends its own copy to this one: the same few
# contact-page rules twice, which is harmless.)
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    set -eu; for f in vendor/*/module-theme-sample-data/fixtures/styles.css; do \
      [ -f "$f" ] || continue; \
      [ -e pub/media/styles.css ] || php -r '$c=preg_replace("/^\/\*[\s\S]+?\*\//","",file_get_contents($argv[1])); if(trim($c)!==""){file_put_contents("pub/media/styles.css",$c); fwrite(STDERR,"sample-data styles.css baked\n");}' "$f"; \
    done
# The injected scopes were only needed for the DB-less static-content:deploy. Strip them
# so the runtime image ships a scope-free config.php (a baked scope block makes
# app:config:import choke on a fresh install).
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    php -r '$f="app/etc/config.php"; $c=include $f; unset($c["scopes"]); file_put_contents($f,"<?php\nreturn ".var_export($c,true).";\n"); fwrite(STDERR,"build-only scopes stripped\n");'

# OpenTelemetry for PHP-FPM (README, "Traces"): the bundle of .platform/otel-* for PHP
# 8.2 and later. The bundle takes the version of each open-telemetry package of the
# application. An application with open-telemetry/sdk, or whose versions no bundle
# fits, gets none.
COPY --chown=docker:docker .platform/otel-composer.json /tmp/otel/composer.json
COPY --chown=docker:docker .platform/otel-composer.lock /tmp/otel/composer.lock
COPY --chown=docker:docker .platform/otel-bootstrap.php /tmp/otel/bootstrap.php
COPY --chown=docker:docker .platform/otel-magento.php /tmp/otel/hooks.php
RUN with=$(php -r '$l = json_decode((string) @file_get_contents("composer.lock"), true); foreach ($l["packages"] ?? [] as $p) { if (strpos($p["name"], "open-telemetry/") === 0) { echo " --with=", $p["name"], ":", $p["version"]; } }'); \
    if ! php -r 'exit(PHP_VERSION_ID >= 80200 ? 0 : 1);' || echo "$with" | grep -q 'open-telemetry/sdk:'; then \
      rm -rf /tmp/otel && mkdir /tmp/otel; \
    elif [ -z "$with" ]; then \
      composer install -d /tmp/otel --no-interaction --no-dev --prefer-dist --optimize-autoloader; \
    elif ! composer update -d /tmp/otel 'open-telemetry/*' --with-all-dependencies $with --no-interaction --no-dev --prefer-dist --optimize-autoloader; then \
      echo "No OpenTelemetry bundle fits the open-telemetry packages of the application, so PHP-FPM sends no spans."; \
      rm -rf /tmp/otel && mkdir /tmp/otel; \
    fi

# Stage 2: php-fpm runtime
#
# Runs under Pod Security Standard `restricted`: numeric non-root
# user, no sudo, nothing that needs privilege escalation. The base image's entrypoint
# re-execs itself through `sudo` to write PHP config from PHP_EXTENSION_*/PHP_INI_*
# variables; here the few files it writes are owned by the app user, and a sudo-less
# entrypoint (.platform/php-entrypoint.sh) and `php` wrapper (.platform/php-wrapper.sh)
# do the same work. Runtime PHP_INI_* variables (dev mode sets opcache ones) still work.
# See docs/PSS-RESTRICTED.md.
#
# OPcache holds a Magento installation: about 50 000 PHP files with the generated code,
# more than the image's 10 000 keys and 128 MB hold once a shop serves its checkout,
# account and GraphQL pages too, and the image's 8 MB of interned strings is full after
# one listing page. The image never changes after the build, so OPcache does not check
# file times; a dev box sets PHP_INI_OPCACHE__VALIDATE_TIMESTAMPS=1 at runtime.
#
# Node is in the runtime image: the cache-clean container of a dev box runs
# mage-os/magento-cache-clean (cache-clean.js) on this image.
FROM thecodingmachine/php:${PHP_VERSION}-v5-fpm-node22 AS php-fpm
ARG PHP_VERSION
# The PHP version of the role `app`, read by the operator (docs/MANUAL-BUILDS.md).
LABEL app.deployyy.php="${PHP_VERSION}"
ENV PHP_EXTENSION_GD=1 PHP_EXTENSION_INTL=1 PHP_EXTENSION_OPCACHE=1 \
    PHP_EXTENSION_PDO_MYSQL=1 PHP_EXTENSION_BCMATH=1 PHP_EXTENSION_SOAP=1 \
    PHP_EXTENSION_SOCKETS=1 PHP_EXTENSION_SODIUM=1 PHP_EXTENSION_XSL=1 \
    PHP_EXTENSION_ZIP=1 PHP_EXTENSION_PCNTL=1 PHP_INI_MEMORY_LIMIT=2G \
    PHP_INI_OPCACHE__ENABLE=1 PHP_INI_DATE__TIMEZONE=Europe/Amsterdam \
    PHP_INI_OPCACHE__MEMORY_CONSUMPTION=512 PHP_INI_OPCACHE__INTERNED_STRINGS_BUFFER=64 \
    PHP_INI_OPCACHE__MAX_ACCELERATED_FILES=130000 PHP_INI_OPCACHE__VALIDATE_TIMESTAMPS=0 \
    TEMPLATE_PHP_INI=production
# The settings of the OpenTelemetry SDK. OTEL_EXPORTER_OTLP_ENDPOINT, a platform variable,
# starts the traces of PHP-FPM (.platform/otel-bootstrap.php).
ENV PHP_EXTENSION_OPENTELEMETRY=1 PHP_EXTENSION_EXCIMER=1 OTEL_PHP_AUTOLOAD_ENABLED=true \
    OTEL_PHP_PSR3_MODE=inject OTEL_METRICS_EXPORTER=none OTEL_LOGS_EXPORTER=none \
    OTEL_EXPORTER_OTLP_TIMEOUT=1000
USER root
# The base image's ~/.bash_profile runs symfony-autocomplete, which prints a PHP 8.4
# deprecation at each terminal login and keeps bash from reading ~/.profile and ~/.bashrc.
RUN rm -f /home/docker/.bash_profile
RUN apt-get update && apt-get install -y --no-install-recommends default-mysql-client \
    && rm -rf /var/lib/apt/lists/*

# PHP mail() pipes to sendmail-tagged: the setting `sendmail_path` in
# zz-mailpit-sendmail.ini of fpm and cli. sendmail-tagged relays over SMTP to
# MAILCATCHER_SMTP_HOST and MAILCATCHER_SMTP_PORT, the mail catcher that the
# platform sets below production.
ENV MAILPIT_VERSION=v1.30.6 \
    MAILPIT_SHA256=00f7570bf47c9683944f6189379ce4b7d4974b1c9cd911f93c55d4ad945bf3d2
COPY .platform/sendmail-tagged /usr/local/bin/sendmail-tagged
RUN curl -fsSL "https://github.com/axllent/mailpit/releases/download/${MAILPIT_VERSION}/mailpit-linux-amd64.tar.gz" \
        -o /tmp/mailpit.tar.gz \
    && echo "${MAILPIT_SHA256}  /tmp/mailpit.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/mailpit.tar.gz -C /usr/local/bin mailpit \
    && chmod +x /usr/local/bin/mailpit /usr/local/bin/sendmail-tagged \
    && rm /tmp/mailpit.tar.gz \
    && printf 'sendmail_path = /usr/local/bin/sendmail-tagged -t\n' \
        | tee "/etc/php/${PHP_VERSION}/fpm/conf.d/zz-mailpit-sendmail.ini" \
              "/etc/php/${PHP_VERSION}/cli/conf.d/zz-mailpit-sendmail.ini" > /dev/null
# n98-magerun2 for a shell of the environment, such as `n98-magerun2 db:query`.
ENV N98_MAGERUN2_VERSION=10.2.0 \
    N98_MAGERUN2_SHA256=113b3acf0b801f262657904a07f4ae6051b8d4f8e77c3b7fc327741e71bd6d7d
RUN curl -fsSL "https://github.com/netz98/n98-magerun2/releases/download/${N98_MAGERUN2_VERSION}/n98-magerun2.phar" \
        -o /usr/local/bin/n98-magerun2 \
    && echo "${N98_MAGERUN2_SHA256}  /usr/local/bin/n98-magerun2" | sha256sum -c - \
    && chmod +x /usr/local/bin/n98-magerun2
# PHP-FPM passes each line of a worker to its own stderr up to log_limit bytes. A log
# line of Deployyy_Platform with a stack trace is longer than the 8192 of the image.
RUN printf '[global]\nlog_limit = 65536\n' > "/etc/php/${PHP_VERSION}/fpm/pool.d/zz-deployyy-log.conf"

# Unprivileged PHP: the app user owns the files the config step writes (the PHP config,
# the php.ini links of TEMPLATE_PHP_INI, the locales of LOCALES), and sudo is gone.
COPY --chmod=0755 .platform/php-entrypoint.sh /usr/local/bin/deployyy-php-entrypoint.sh
COPY --chmod=0755 .platform/php-wrapper.sh /usr/bin/php
COPY --from=builder /tmp/php-extensions /usr/local/lib/deployyy/php-extensions
RUN set -eux; \
    ln -sf "/usr/lib/php/${PHP_VERSION}/php.ini-${TEMPLATE_PHP_INI}.cli" "/etc/php/${PHP_VERSION}/cli/php.ini"; \
    ln -sf "/usr/lib/php/${PHP_VERSION}/php.ini-${TEMPLATE_PHP_INI}" "/etc/php/${PHP_VERSION}/fpm/php.ini"; \
    test -e "/etc/php/${PHP_VERSION}/cli/php.ini" && test -e "/etc/php/${PHP_VERSION}/fpm/php.ini"; \
    touch "/etc/php/${PHP_VERSION}/mods-available/generated_conf.ini"; \
    chown -R docker:docker "/etc/php/${PHP_VERSION}/cli/conf.d" "/etc/php/${PHP_VERSION}/fpm/conf.d" \
        /var/lib/php/modules "/etc/php/${PHP_VERSION}/mods-available/generated_conf.ini" \
        /opt/php_env_fingerprint /usr/lib/locale; \
    chown docker:docker "/etc/php/${PHP_VERSION}/cli" "/etc/php/${PHP_VERSION}/fpm"; \
    gpasswd -d docker sudo || true; \
    rm -f /etc/sudoers.d/*; \
    su docker -s /bin/bash -c /usr/local/bin/deployyy-php-entrypoint.sh
# The tree arrives in layers. The packages of composer.lock keep their layer
# between commits, so a server with the previous build downloads only the
# code, the generated code and the static files.
COPY --from=builder --chown=docker:docker --exclude=composer --exclude=autoload.php /tmp/magento/vendor /var/www/html/vendor
COPY --from=builder --chown=docker:docker --exclude=vendor --exclude=generated --exclude=pub/static /tmp/magento /var/www/html
COPY --from=builder --chown=docker:docker /tmp/magento/vendor/composer /var/www/html/vendor/composer
COPY --from=builder --chown=docker:docker /tmp/magento/vendor/autoload.php /var/www/html/vendor/autoload.php
COPY --from=builder --chown=docker:docker /tmp/magento/generated /var/www/html/generated
COPY --from=builder --chown=docker:docker /tmp/magento/pub/static /var/www/html/pub/static
WORKDIR /var/www/html
COPY --chown=docker:docker .platform/env.php /var/www/html/app/etc/env.php
# This env.php sets the host-derived values as CONFIG__ variables, outside the
# `system` section Magento hashes. The operator reads the label from the image
# and leaves those values out of its import hash.
LABEL app.deployyy.config-env="1"
# Magento's configuration check (plugin configHash) is disabled; the build fails
# otherwise (below). The operator then imports a configuration-only release while
# the previous pods serve.
LABEL app.deployyy.config-check="off"
# Numeric, so the kubelet can verify runAsNonRoot without a securityContext.
LABEL app.deployyy.pod-security="restricted"
# Magento rewrites app/etc/env.php as static values whenever it saves deployment
# config (DeploymentConfig\Writer), which drops env.php's $_ENV assignments of the
# CONFIG__ values. A read-only copy runs before every PHP script, in its own scope, so
# every request and command gets them.
# Plain COPY and chmod in a RUN: COPY --chmod also sets the mode of the directory it
# creates, and a directory without x stops every PHP process (exit 255).
COPY .platform/env.php /usr/local/lib/deployyy/env.php
COPY --from=builder /tmp/otel /usr/local/lib/deployyy/otel
RUN printf '%s\n' '<?php' '(static function (): void { require __DIR__ . "/env.php"; })();' \
      'if (is_file(__DIR__ . "/otel/bootstrap.php")) { require __DIR__ . "/otel/bootstrap.php"; }' \
      > /usr/local/lib/deployyy/prepend.php \
    && chown -R root:root /usr/local/lib/deployyy \
    && chmod 0755 /usr/local/lib/deployyy \
    && chmod 0644 /usr/local/lib/deployyy/env.php /usr/local/lib/deployyy/prepend.php
ENV PHP_INI_AUTO_PREPEND_FILE=/usr/local/lib/deployyy/prepend.php
USER 1000:1000
# A script as the runtime user (docker, uid 1000) must run the prepend file, or the
# build fails. `php -r` skips auto_prepend_file, so the check is a script. The plugin
# configHash must be off in every compiled area, or the build fails.
RUN printf '%s\n' '<?php' \
      'if (!isset($_ENV["CONFIG__DEFAULT__CATALOG__SEARCH__OPENSEARCH_SERVER_HOSTNAME"])) {' \
      '    fwrite(STDERR, "auto_prepend_file did not run as " . get_current_user() . "\n");' \
      '    exit(1);' \
      '}' \
      'echo "auto_prepend_file ran\n";' > /tmp/prepend-check.php \
    && php /tmp/prepend-check.php && rm /tmp/prepend-check.php \
    && php .platform/platform-module.php verify
ENTRYPOINT ["/usr/local/bin/deployyy-php-entrypoint.sh"]
CMD ["php-fpm"]

# Stage 3: nginx (serves pub/, proxies PHP to FPM on :9000)
#
# nginx-unprivileged: the master runs as uid 101 and listens on
# 8080 (the platform port), pid and temp files under /tmp — no root, no capabilities.
FROM nginxinc/nginx-unprivileged:1.26-alpine AS nginx
COPY .platform/nginx-default.conf /etc/nginx/conf.d/default.conf
USER root
# OS security fixes the base image does not have yet: the build's image scan
# fails on a fixable CRITICAL finding (.github/actions/build-scan).
# PLATFORM_OS_UPDATES_DAY (the build date) re-runs this once a day even when
# the layer is cached. nginx itself comes from nginx.org and is not upgraded.
ARG PLATFORM_OS_UPDATES_DAY=""
RUN apk upgrade --no-cache
# The project's nginx files (.platform/nginx/*.conf), checked with the server block.
RUN --mount=type=bind,source=.platform,target=/tmp/platform \
    mkdir -p /etc/nginx/project.d \
    && if ls /tmp/platform/nginx/*.conf >/dev/null 2>&1; then cp /tmp/platform/nginx/*.conf /etc/nginx/project.d/; fi
# The check runs as the runtime user: as root it leaves /tmp/nginx.pid owned by root, and
# nginx then cannot start as uid 101.
USER 101:101
RUN nginx -t
COPY --from=builder --exclude=static /tmp/magento/pub /var/www/html/pub
COPY --from=builder /tmp/magento/pub/static /var/www/html/pub/static
LABEL app.deployyy.pod-security="restricted"
