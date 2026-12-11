# syntax=docker/dockerfile:1.19
# PLATFORM BUILD RECIPE — Laravel. The hosted build
# (deployyy-operator internal/build) overlays it into a project checkout
# UNLESS the project ships its own Dockerfile (a repo-local Dockerfile wins
# wholesale; repo-local .platform/* files win per file).
#
# The image contract the deployyy LaravelApp platform runs (deployyy-operator
# internal/platform/laravel):
#   - target php-fpm: the application at /var/www/html, php-fpm on :9000,
#     `supercronic` on PATH (thecodingmachine/php ships it) for a declared
#     schedule; everything configured through environment variables
#     (laravel-env + app-vars), never a baked .env;
#   - target nginx: public/ and the server block, :8080, PHP to 127.0.0.1:9000.
#
# Build-args (the hosted build resolves them):
#   PHP_VERSION — resolved from composer.json, composer.lock and the line's PHP range/default.
#   BASE_IMAGE  — digest-pinned base image from the recipe's `bases`.
ARG PHP_VERSION=8.4
ARG BASE_IMAGE=thecodingmachine/php:${PHP_VERSION}-v5-fpm-node22

# The directories of the composer.json path repositories, for the dependency
# step: a change elsewhere in the code keeps the dependency layer.
FROM ${BASE_IMAGE} AS path-repositories
COPY . /tmp/src/
RUN php /tmp/src/.platform/path-repositories.php /tmp/src /tmp/path-repositories

FROM ${BASE_IMAGE} AS builder
# Node.js tools print colour without a terminal; the build log keeps it.
ARG FORCE_COLOR=1
ENV PHP_EXTENSION_GD=1 PHP_EXTENSION_INTL=1 PHP_EXTENSION_BCMATH=1 \
    PHP_EXTENSION_PDO_MYSQL=1 PHP_EXTENSION_PDO_PGSQL=1 PHP_EXTENSION_REDIS=1 \
    PHP_EXTENSION_ZIP=1 PHP_EXTENSION_PCNTL=1 PHP_EXTENSION_EXIF=1 \
    PHP_INI_MEMORY_LIMIT=2G
# A build installs each version that the code names. A security advisory, an
# abandoned package or the cooldown of a new release stops no build: the audit
# step prints the advisories as warnings.
ENV COMPOSER_NO_BLOCKING=1
COPY .platform/php-extensions.php .platform/php-build-env.sh /usr/local/lib/deployyy/
USER docker
COPY --chown=docker:docker composer.json composer.lock* /tmp/app/
COPY --from=path-repositories --chown=docker:docker /tmp/path-repositories/ /tmp/app/
WORKDIR /tmp/app
# The extensions that composer.json and composer.lock require: on in each PHP
# step (php-build-env.sh) and in the image (php-env.sh).
RUN php /usr/local/lib/deployyy/php-extensions.php /tmp/php-extensions
# Dependencies first, without the project's scripts (they need the code):
# only composer.json/lock invalidate this layer. composer's credentials
# (auth.json content) arrive as the BuildKit secret composer-auth, exported as
# COMPOSER_AUTH for the step only: in no layer and no build cache, and a
# changed token does not change the cache key.
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    --mount=type=secret,id=composer-auth,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    if [ -s /run/secrets/composer-auth ]; then export COMPOSER_AUTH="$(cat /run/secrets/composer-auth)"; fi; \
    composer install --no-interaction --no-dev --prefer-dist --no-scripts --no-autoloader
COPY --chown=docker:docker . /tmp/app/
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    --mount=type=secret,id=composer-auth,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    if [ -s /run/secrets/composer-auth ]; then export COMPOSER_AUTH="$(cat /run/secrets/composer-auth)"; fi; \
    composer install --no-interaction --no-dev --prefer-dist --optimize-autoloader
# The security advisories of the locked packages, as warnings. The step never
# fails the build.
RUN composer audit --locked --no-dev --format=plain --abandoned=report --ignore-unreachable 2>&1 \
      | sed 's/^/WARNING: /' || true
# Front-end assets (Vite/Mix) when the project has any; node_modules stays
# behind in this stage. git's configuration from the BuildKit secret build-env
# (GIT_CONFIG_*: on a hosted build, a GitHub token for private git
# dependencies) is exported for this step only. Only those single-line
# assignments and the PHP ones are evaluated: the other variables (NODE_ENV)
# would change what npm installs. A Vite plugin can run `php artisan`.
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    . /usr/local/lib/deployyy/php-build-env.sh; \
    if [ -f package.json ]; then \
      if [ -f /run/secrets/build-env ]; then set -a; \
        eval "$(sed -nE "\#^GIT_CONFIG_[A-Z0-9_]*=('[^']*'|[A-Za-z0-9_@%+=:,./-]*)\$#p" /run/secrets/build-env)"; set +a; fi; \
      if [ -f package-lock.json ]; then npm ci; else npm install; fi \
      && npm run build --if-present \
      && rm -rf node_modules; \
    fi

# OpenTelemetry for PHP-FPM (README, "Traces"): the bundle of .platform/otel-* for PHP
# 8.2 and later. The bundle takes the version of each open-telemetry package of the
# application. An application with open-telemetry/sdk, or whose versions no bundle
# fits, gets none.
COPY --chown=docker:docker .platform/otel-composer.json /tmp/otel/composer.json
COPY --chown=docker:docker .platform/otel-composer.lock /tmp/otel/composer.lock
COPY --chown=docker:docker .platform/otel-bootstrap.php /tmp/otel/bootstrap.php
COPY --chown=docker:docker .platform/otel-laravel.php /tmp/otel/hooks.php
RUN with=$(php -r '$l = json_decode((string) @file_get_contents("composer.lock"), true); foreach ($l["packages"] ?? [] as $p) { if (strpos($p["name"], "open-telemetry/") === 0) { echo " --with=", $p["name"], ":", $p["version"]; } }'); \
    if ! php -r 'exit(PHP_VERSION_ID >= 80200 ? 0 : 1);' || echo "$with" | grep -q 'open-telemetry/sdk:'; then \
      rm -rf /tmp/otel && mkdir /tmp/otel; \
    elif [ -z "$with" ]; then \
      composer install -d /tmp/otel --no-interaction --no-dev --prefer-dist --optimize-autoloader; \
    elif ! composer update -d /tmp/otel 'open-telemetry/*' --with-all-dependencies $with --no-interaction --no-dev --prefer-dist --optimize-autoloader; then \
      echo "No OpenTelemetry bundle fits the open-telemetry packages of the application, so PHP-FPM sends no spans."; \
      rm -rf /tmp/otel && mkdir /tmp/otel; \
    fi

FROM ${BASE_IMAGE} AS php-fpm
ARG PHP_VERSION
# The PHP version of the role `app`, read by the operator (docs/MANUAL-BUILDS.md).
LABEL app.deployyy.php="${PHP_VERSION}"
ENV PHP_EXTENSION_GD=1 PHP_EXTENSION_INTL=1 PHP_EXTENSION_BCMATH=1 \
    PHP_EXTENSION_PDO_MYSQL=1 PHP_EXTENSION_PDO_PGSQL=1 PHP_EXTENSION_REDIS=1 \
    PHP_EXTENSION_ZIP=1 PHP_EXTENSION_PCNTL=1 PHP_EXTENSION_EXIF=1 \
    PHP_EXTENSION_OPCACHE=1 PHP_INI_OPCACHE__ENABLE=1 \
    PHP_INI_MEMORY_LIMIT=512M PHP_INI_DATE__TIMEZONE=Europe/Amsterdam \
    TEMPLATE_PHP_INI=production
# The settings of the OpenTelemetry SDK. OTEL_EXPORTER_OTLP_ENDPOINT, a platform variable,
# starts the traces of PHP-FPM (.platform/otel-bootstrap.php).
ENV PHP_EXTENSION_OPENTELEMETRY=1 PHP_EXTENSION_EXCIMER=1 OTEL_PHP_AUTOLOAD_ENABLED=true \
    OTEL_PHP_PSR3_MODE=inject OTEL_METRICS_EXPORTER=none OTEL_LOGS_EXPORTER=none \
    OTEL_EXPORTER_OTLP_TIMEOUT=1000
# `php artisan migrate` loads a schema dump (database/schema/) with the client
# of the database: `mysql`, `mariadb` or `psql`.
USER root
RUN apt-get update && apt-get install -y --no-install-recommends mariadb-client postgresql-client \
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
USER docker
# The tree arrives in layers. The packages of composer.lock keep their layer
# between commits, so a server with the previous build downloads only the
# code and the files that composer and npm write.
COPY --from=builder --chown=docker:docker --exclude=composer --exclude=autoload.php /tmp/app/vendor /var/www/html/vendor
COPY --from=builder --chown=docker:docker --exclude=vendor /tmp/app /var/www/html
COPY --from=builder --chown=docker:docker /tmp/app/vendor/composer /var/www/html/vendor/composer
COPY --from=builder --chown=docker:docker /tmp/app/vendor/autoload.php /var/www/html/vendor/autoload.php
WORKDIR /var/www/html
# Writable runtime directories: the container filesystem is per pod, and
# everything that must outlive one goes to Redis, the database or S3.
RUN mkdir -p storage/framework/cache storage/framework/sessions \
             storage/framework/views storage/logs bootstrap/cache
# The base image's ~/.bash_profile runs symfony-autocomplete, which prints a PHP 8.4
# deprecation at each terminal login and keeps bash from reading ~/.profile and ~/.bashrc.
RUN rm -f /home/docker/.bash_profile
# The entrypoint and `php` run with PHP_EXTENSIONS of the build (php-env.sh).
USER root
COPY --from=builder /tmp/php-extensions /usr/local/lib/deployyy/php-extensions
COPY --chmod=0755 .platform/php-env.sh /usr/local/bin/deployyy-php-env
RUN mv /usr/bin/php /usr/bin/php-image \
    && printf '%s\n' '#!/bin/sh' 'exec /usr/local/bin/deployyy-php-env /usr/bin/php-image "$@"' > /usr/bin/php \
    && chmod 0755 /usr/bin/php
USER docker
# The links of `links` in config/filesystems.php, such as public/storage. A
# link names its target by the path of this image, and the nginx image has
# the app at the same path. The step reads the build variables, such as
# DEPLOYYY=1, with the single-line assignments of the secret build-env.
RUN --mount=type=secret,id=build-env,required=false,mode=0444 \
    if [ -f /run/secrets/build-env ]; then set -a; \
      eval "$(sed -nE "\#^[A-Za-z_][A-Za-z0-9_]*=('[^']*'|[A-Za-z0-9_@%+=:,./-]*)\$#p" /run/secrets/build-env)"; set +a; fi; \
    php artisan storage:link --force
USER root
COPY --from=builder /tmp/otel /usr/local/lib/deployyy/otel
RUN printf '%s\n' '<?php' 'if (is_file(__DIR__ . "/otel/bootstrap.php")) { require __DIR__ . "/otel/bootstrap.php"; }' \
      > /usr/local/lib/deployyy/prepend.php \
    && chmod -R a+rX /usr/local/lib/deployyy
ENV PHP_INI_AUTO_PREPEND_FILE=/usr/local/lib/deployyy/prepend.php
USER docker
ENTRYPOINT ["/usr/local/bin/deployyy-php-env", "/usr/local/bin/docker-entrypoint.sh"]
CMD ["php-fpm"]

FROM nginx:1.26-alpine AS nginx
# OS security fixes the base image does not have yet: the build's image scan
# fails on a fixable CRITICAL finding (.github/actions/build-scan).
# PLATFORM_OS_UPDATES_DAY (the build date) re-runs this once a day even when
# the layer is cached. nginx itself comes from nginx.org and is not upgraded.
ARG PLATFORM_OS_UPDATES_DAY=""
RUN apk upgrade --no-cache
COPY .platform/nginx-default.conf /etc/nginx/conf.d/default.conf
# The project's nginx files (.platform/nginx/*.conf), checked with the server block.
RUN --mount=type=bind,source=.platform,target=/tmp/platform \
    mkdir -p /etc/nginx/project.d \
    && if ls /tmp/platform/nginx/*.conf >/dev/null 2>&1; then cp /tmp/platform/nginx/*.conf /etc/nginx/project.d/; fi \
    && nginx -t
COPY --from=php-fpm /var/www/html/public /var/www/html/public
