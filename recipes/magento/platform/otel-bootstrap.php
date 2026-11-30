<?php
// OpenTelemetry for a PHP-FPM request with OTEL_EXPORTER_OTLP_ENDPOINT
// (README, "Traces"). The classes of this bundle load after those of the
// application, so the application keeps its own versions of shared packages.
// The SDK and the instrumentations start when the application registers its
// composer autoloader, with the server span of the request from its traceparent.
// Excimer samples the CPU time of the request for its profile.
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
    // The CPU samples of the request, labelled with its server span, go to
    // PYROSCOPE_SERVER_ADDRESS (README, "Profiles").
    $profiler = null;
    if (extension_loaded('excimer') && getenv('PYROSCOPE_SERVER_ADDRESS')) {
        $profiler = new \ExcimerProfiler();
        $profiler->setEventType(EXCIMER_CPU);
        $profiler->setPeriod(0.01);
        $profiler->start();
    }
    // The call stacks of the request over time, a sample of the wall clock each
    // millisecond, for the performance view of the request (README, "Profiles").
    $wall = null;
    $wallStart = microtime(true);
    if (extension_loaded('excimer')) {
        $wall = new \ExcimerProfiler();
        $wall->setEventType(EXCIMER_REAL);
        $wall->setPeriod(0.001);
        $wall->start();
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

    // The end of the span, the call stacks and the profile of the request run after its
    // response: after each shutdown function of the application, such as the page of a
    // fatal error, and before the export of the spans, which the SDK puts last.
    $telemetry = null;
    register_shutdown_function(static function () use (&$telemetry): void {
        if ($telemetry !== null) {
            register_shutdown_function($telemetry);
        }
    });
    $started = false;
    \OpenTelemetry\Instrumentation\hook(ClassLoader::class, 'register', post: static function () use (&$started, &$telemetry, $profiler, $wall, $wallStart): void {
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
        $telemetry = static function () use ($span, $scope, $profiler, $method, $wall, $wallStart): void {
            $status = http_response_code() ?: 200;
            fastcgi_finish_request();
            $span->setAttribute('http.response.status_code', $status);
            if ($status >= 500) {
                $span->setStatus(StatusCode::STATUS_ERROR);
            }
            // deployyy.frames: the blocks of the call stacks over time of a request of 200 ms
            // or longer. A block is a function at a depth from a start to an end, in tenths of
            // a millisecond from the start of the request. A sample that counts more than one
            // tick ends a wait in a blocking call, and its stack is the stack after the call
            // returned: the wait is a block Waiting below the callers that the samples before
            // and after the wait share. At most 5,000 blocks, the longest.
            $requestStart = $_SERVER['REQUEST_TIME_FLOAT'] ?? $wallStart;
            if ($wall !== null) {
                $wall->stop();
                if (microtime(true) - $requestStart >= 0.2) {
                    $period = 0.001;
                    $offset = $wallStart - $requestStart;
                    $blocks = [];
                    $open = [];
                    $close = static function (int $from) use (&$open, &$blocks): void {
                        for ($depth = count($open) - 1; $depth >= $from; $depth--) {
                            $blocks[] = $open[$depth];
                        }
                        array_splice($open, $from);
                    };
                    $add = static function (array $stack, float $start, float $end) use (&$open, $close, $period): void {
                        foreach ($stack as $depth => $name) {
                            if (isset($open[$depth]) && $open[$depth][3] === $name && $open[$depth][2] >= $start - 2 * $period) {
                                $open[$depth][2] = $end;
                                continue;
                            }
                            $close($depth);
                            $open[$depth] = [$depth, $start, $end, $name];
                        }
                        $close(count($stack));
                    };
                    $previous = [];
                    foreach ($wall->getLog() as $entry) {
                        $end = $offset + $entry->getTimestamp();
                        $ticks = $entry->getEventCount();
                        $stack = array_map(
                            static fn (array $frame): string => isset($frame['function'])
                                ? (isset($frame['class']) ? $frame['class'] . '::' : '') . $frame['function']
                                : basename($frame['file'] ?? ''),
                            array_reverse($entry->getTrace())
                        );
                        if ($ticks > 1) {
                            // The function of the sample before the wait can have returned before it.
                            // The script itself, at depth 0, returns only at the end.
                            $shared = [];
                            foreach (array_slice($stack, 0, max(1, count($previous) - 1)) as $depth => $name) {
                                if (($previous[$depth] ?? null) !== $name) {
                                    break;
                                }
                                $shared[] = $name;
                            }
                            $waitStart = $end - $ticks * $period;
                            $add($shared, $waitStart, $end - $period);
                            $blocks[] = [count($shared), $waitStart, $end - $period, 'Waiting'];
                        }
                        $add($stack, $end - $period, $end);
                        $previous = $stack;
                    }
                    $close(0);
                    usort($blocks, static fn (array $a, array $b): int => ($b[2] - $b[1]) <=> ($a[2] - $a[1]));
                    $names = [];
                    $flat = [];
                    foreach (array_slice($blocks, 0, 5000) as [$depth, $start, $end, $name]) {
                        $index = $names[$name] ??= count($names);
                        array_push($flat, $depth, (int) round($start * 10000), (int) round(($end - $start) * 10000), $index);
                    }
                    if ($flat !== []) {
                        $span->setAttribute('deployyy.frames', json_encode(['names' => array_keys($names), 'blocks' => $flat]));
                    }
                }
            }
            $collapsed = '';
            if ($profiler !== null) {
                $profiler->stop();
                $collapsed = $profiler->getLog()->formatCollapsed();
            }
            $spanId = $span->getContext()->getSpanId();
            if ($collapsed !== '') {
                $span->setAttribute('pyroscope.profile.id', $spanId);
            }
            $scope->detach();
            $span->end();
            if ($collapsed === '') {
                return;
            }
            // A pprof profile of process_cpu, each sample with the label span_id, as the
            // span profiles of the Pyroscope SDKs.
            $varint = static function (int $v): string {
                $s = '';
                while ($v >= 0x80) {
                    $s .= chr(($v & 0x7f) | 0x80);
                    $v >>= 7;
                }
                return $s . chr($v);
            };
            $bytes = static fn (int $field, string $payload): string => $varint($field << 3 | 2) . $varint(strlen($payload)) . $payload;
            $int = static fn (int $field, int $value): string => $varint($field << 3) . $varint($value);
            $strings = ['' => 0];
            $str = static function (string $s) use (&$strings): int {
                return $strings[$s] ??= count($strings);
            };
            $period = 10_000_000;
            $label = $bytes(3, $int(1, $str('span_id')) . $int(2, $str($spanId)));
            $functions = [];
            $pprof = $bytes(1, $int(1, $str('cpu')) . $int(2, $str('nanoseconds')));
            foreach (explode("\n", trim($collapsed)) as $line) {
                if (!preg_match('/^(.*) (\d+)$/', $line, $m)) {
                    continue;
                }
                $locations = '';
                foreach (array_reverse(explode(';', $m[1])) as $frame) {
                    $locations .= $varint($functions[$frame] ??= count($functions) + 1);
                }
                $pprof .= $bytes(2, $bytes(1, $locations) . $bytes(2, $varint((int) $m[2] * $period)) . $label);
            }
            foreach ($functions as $name => $id) {
                $pprof .= $bytes(4, $int(1, $id) . $bytes(4, $int(1, $id))) . $bytes(5, $int(1, $id) . $int(2, $str($name)));
            }
            $pprof .= $int(9, (int) (($_SERVER['REQUEST_TIME_FLOAT'] ?? microtime(true)) * 1e9))
                . $int(10, (int) ((microtime(true) - ($_SERVER['REQUEST_TIME_FLOAT'] ?? microtime(true))) * 1e9))
                . $bytes(11, $int(1, $str('cpu')) . $int(2, $str('nanoseconds'))) . $int(12, $period);
            foreach (array_keys($strings) as $s) {
                $pprof .= $bytes(6, (string) $s);
            }
            $namespace = trim((string) @file_get_contents('/var/run/secrets/kubernetes.io/serviceaccount/namespace'));
            // route is the group of the request: the name of its span, such as GET graphql ProductPage2.
            $labels = ['__name__' => 'process_cpu', 'service_name' => $namespace . '/php-requests', 'namespace' => $namespace, 'pod' => gethostname(),
                'route' => $span instanceof \OpenTelemetry\SDK\Trace\ReadableSpanInterface ? $span->getName() : $method];
            @file_get_contents(rtrim((string) getenv('PYROSCOPE_SERVER_ADDRESS'), '/') . '/push.v1.PusherService/Push', false, stream_context_create(['http' => [
                'method' => 'POST',
                'header' => "Content-Type: application/json\r\n",
                'content' => json_encode(['series' => [[
                    'labels' => array_map(static fn ($name, $value) => ['name' => $name, 'value' => $value], array_keys($labels), $labels),
                    'samples' => [['rawProfile' => base64_encode($pprof), 'ID' => $spanId]],
                ]]]),
                'timeout' => 1,
                'ignore_errors' => true,
            ]]));
        };
    });
})();
