<?php
// OpenTelemetry for a PHP-FPM request with OTEL_EXPORTER_OTLP_ENDPOINT
// (README, "Traces"). The classes of this bundle load after those of the
// application, so the application keeps its own versions of shared packages.
// The SDK and the instrumentations start when the application registers its
// composer autoloader, with the server span of the request from its traceparent.
declare(strict_types=1);

use Composer\Autoload\ClassLoader;
use OpenTelemetry\API\Globals;
use OpenTelemetry\API\Trace\SpanKind;
use OpenTelemetry\API\Trace\StatusCode;
use OpenTelemetry\Context\Context;

(static function (): void {
    if (PHP_SAPI !== 'fpm-fcgi' || !getenv('OTEL_EXPORTER_OTLP_ENDPOINT') || !extension_loaded('opentelemetry')
        || !is_file(__DIR__ . '/vendor/composer/ClassLoader.php')) {
        return;
    }
    // A request without a sampled traceparent, such as a health check of the kubelet, loads no
    // part of the bundle: OTEL_TRACES_SAMPLER=parentbased_always_off records no span of it.
    if (!preg_match('/^[0-9a-f]{2}-[0-9a-f]{32}-[0-9a-f]{16}-([0-9a-f]{2})$/', $_SERVER['HTTP_TRACEPARENT'] ?? '', $flags)
        || !(hexdec($flags[1]) & 1)) {
        return;
    }
    if (!class_exists(ClassLoader::class, false)) {
        require __DIR__ . '/vendor/composer/ClassLoader.php';
    }
    $loader = new ClassLoader(__DIR__ . '/vendor');
    foreach (require __DIR__ . '/vendor/composer/autoload_psr4.php' as $prefix => $paths) {
        $loader->setPsr4($prefix, $paths);
    }
    foreach (require __DIR__ . '/vendor/composer/autoload_namespaces.php' as $prefix => $paths) {
        $loader->set($prefix, $paths);
    }
    $loader->addClassMap(require __DIR__ . '/vendor/composer/autoload_classmap.php');
    spl_autoload_register([$loader, 'loadClass'], true, false);

    $started = false;
    \OpenTelemetry\Instrumentation\hook(ClassLoader::class, 'register', post: static function () use (&$started): void {
        if ($started) {
            return;
        }
        $started = true;
        // A package that the application has too keeps the files of the application.
        $vendors = method_exists(ClassLoader::class, 'getRegisteredLoaders') ? array_keys(ClassLoader::getRegisteredLoaders()) : [];
        $files = [];
        foreach (require __DIR__ . '/vendor/composer/autoload_files.php' as $id => $file) {
            $package = implode('/', array_slice(explode('/', substr($file, strlen(__DIR__ . '/vendor/'))), 0, 2));
            foreach ($vendors as $vendor) {
                if (is_dir($vendor . '/' . $package)) {
                    continue 2;
                }
            }
            $files[$id] = $file;
        }
        foreach ($files as $id => $file) {
            if (empty($GLOBALS['__composer_autoload_files'][$id])) {
                $GLOBALS['__composer_autoload_files'][$id] = true;
                require $file;
            }
        }
        $method = $_SERVER['REQUEST_METHOD'] ?? 'GET';
        $parent = Globals::propagator()->extract(array_change_key_case(getallheaders()));
        $span = Globals::tracerProvider()->getTracer('deployyy')->spanBuilder($method)
            ->setParent($parent)
            ->setSpanKind(SpanKind::KIND_SERVER)
            ->setStartTimestamp((int) (($_SERVER['REQUEST_TIME_FLOAT'] ?? microtime(true)) * 1e9))
            ->setAttribute('http.request.method', $method)
            ->setAttribute('url.path', parse_url($_SERVER['REQUEST_URI'] ?? '/', PHP_URL_PATH))
            ->setAttribute('server.address', $_SERVER['HTTP_HOST'] ?? null)
            ->startSpan();
        $scope = $span->storeInContext(Context::getCurrent())->activate();
        // A framework instrumentation reads the parent of its span from the request
        // headers, so they name this span.
        $headers = [];
        Globals::propagator()->inject($headers);
        foreach ($headers as $name => $value) {
            $_SERVER['HTTP_' . strtoupper(str_replace('-', '_', $name))] = $value;
        }
        // The spans of the framework of the recipe, such as otel-magento.php.
        if (is_file(__DIR__ . '/hooks.php')) {
            (require __DIR__ . '/hooks.php')($span, $method);
        }
        register_shutdown_function(static function () use ($span, $scope): void {
            $status = http_response_code() ?: 200;
            $span->setAttribute('http.response.status_code', $status);
            if ($status >= 500) {
                $span->setStatus(StatusCode::STATUS_ERROR);
            }
            $scope->detach();
            $span->end();
        });
    });
})();
