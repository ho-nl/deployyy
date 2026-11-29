<?php
// Spans of Laravel under the server span of a PHP-FPM request, beside the
// Laravel instrumentation of the bundle (README, "Traces"): each Redis
// command, at most 300 per request, and the route as the name of the
// server span.
declare(strict_types=1);

use OpenTelemetry\API\Common\Time\Clock;
use OpenTelemetry\API\Globals;
use OpenTelemetry\API\Trace\SpanInterface;
use OpenTelemetry\API\Trace\SpanKind;
use OpenTelemetry\API\Trace\StatusCode;

use function OpenTelemetry\Instrumentation\hook;

return static function (SpanInterface $root, string $method): void {
    $tracer = Globals::tracerProvider()->getTracer('deployyy.laravel');
    $clock = Clock::getDefault();
    $count = 0;
    $time = 0;
    $open = [];

    // Cache, sessions and queues call Redis through Connection::command. A
    // subclass, such as PhpRedisConnection, calls it again with parent::command.
    hook('Illuminate\\Redis\\Connections\\Connection', 'command', pre: static function ($connection, array $params, string $class) use ($tracer, $clock, &$count, &$open): void {
        if ($class !== 'Illuminate\\Redis\\Connections\\Connection') {
            $open[] = [null, null, null];
            return;
        }
        $command = strtoupper((string) ($params[0] ?? ''));
        $count++;
        $span = $count <= 300
            ? $tracer->spanBuilder('redis ' . $command)->setSpanKind(SpanKind::KIND_CLIENT)
                ->setAttributes(['db.system.name' => 'redis', 'db.operation.name' => $command])->startSpan()
            : null;
        $open[] = [$clock->now(), $span, $span?->activate()];
    }, post: static function ($connection, array $params, $result, ?Throwable $exception) use ($clock, &$time, &$open): void {
        [$start, $span, $scope] = array_pop($open) ?? [null, null, null];
        if ($start !== null) {
            $time += $clock->now() - $start;
        }
        if ($span === null) {
            return;
        }
        $scope->detach();
        if ($exception !== null) {
            $span->recordException($exception);
            $span->setStatus(StatusCode::STATUS_ERROR, $exception->getMessage());
        }
        $span->end();
    });

    register_shutdown_function(static function () use ($root, $method, &$count, &$time): void {
        try {
            $container = Illuminate\Container\Container::getInstance();
            $route = $container->bound('router') ? $container->make('router')->current() : null;
            if ($route !== null) {
                $uri = '/' . ltrim($route->uri(), '/');
                $root->updateName($method . ' ' . $uri);
                $root->setAttribute('http.route', $uri);
            }
        } catch (Throwable) {
        }
        if ($count > 0) {
            $root->setAttributes(['laravel.redis.count' => $count, 'laravel.redis.duration_ms' => round($time / 1e6, 1)]);
        }
    });
};
