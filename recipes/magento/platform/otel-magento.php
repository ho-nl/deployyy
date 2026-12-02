<?php
// Spans and counts of Magento under the server span of a PHP-FPM request
// (README, "Traces"). Each kind of span has a limit per request; the counts
// and the times on the server span hold each call, also past the limit.
declare(strict_types=1);

use OpenTelemetry\API\Common\Time\Clock;
use OpenTelemetry\API\Globals;
use OpenTelemetry\API\Trace\SpanInterface;
use OpenTelemetry\API\Trace\SpanKind;
use OpenTelemetry\API\Trace\StatusCode;

use function OpenTelemetry\Instrumentation\hook;

return static function (SpanInterface $root, string $method): void {
    $tracer = Globals::tracerProvider()->getTracer('deployyy.magento');
    $clock = Clock::getDefault();
    $limits = ['sql' => 500, 'redis' => 300, 'resolver' => 200, 'search' => 50, 'slow' => 100];
    $counts = [];
    $times = [];
    $spans = 0;
    $named = false;
    // A plugin of a class runs through its generated Interceptor, which calls
    // the same method of the same object again: only the outer call counts.
    $running = [];
    $enter = static function (string $hook, ?object $object) use (&$running): ?string {
        $key = $hook . '#' . ($object === null ? 0 : spl_object_id($object));
        if (isset($running[$key])) {
            return null;
        }
        $running[$key] = true;
        return $key;
    };
    $leave = static function (?string $key) use (&$running): void {
        if ($key !== null) {
            unset($running[$key]);
        }
    };

    $client = static function (string $kind, string $name, array $attributes) use ($tracer, $limits, &$counts, &$spans): ?array {
        $counts[$kind] = ($counts[$kind] ?? 0) + 1;
        if ($counts[$kind] > $limits[$kind]) {
            return null;
        }
        $spans++;
        $span = $tracer->spanBuilder($name)->setSpanKind(SpanKind::KIND_CLIENT)->setAttributes($attributes)->startSpan();
        return [$span, $span->activate()];
    };
    $close = static function (?array $open, ?Throwable $exception): void {
        if ($open === null) {
            return;
        }
        [$span, $scope] = $open;
        $scope->detach();
        if ($exception !== null) {
            $span->recordException($exception);
            $span->setStatus(StatusCode::STATUS_ERROR, $exception->getMessage());
        }
        $span->end();
    };

    // SQL: one span per statement.
    $sql = [];
    $statement = static function (string $query) use ($client, $clock, &$sql): void {
        preg_match('/^\s*(\w+)/', $query, $operation);
        preg_match('/\b(?:FROM|INTO|UPDATE|JOIN)\s+`?([\w.]+)`?/i', $query, $table);
        $operation = strtoupper($operation[1] ?? 'SQL');
        $sql[] = [$clock->now(), $client('sql', trim($operation . ' ' . ($table[1] ?? '')), [
            'db.system.name' => 'mysql',
            'db.operation.name' => $operation,
            'db.query.text' => substr($query, 0, 2048),
        ])];
    };
    // A statement of 1 ms or longer keeps the calls of the app that led to it,
    // at most 50 statements of 50 calls each, within the trace size of Tempo.
    $stacks = 0;
    $statementEnd = static function ($object, array $params, $result, ?Throwable $exception) use ($close, $clock, &$sql, &$times, &$stacks): void {
        [$start, $open] = array_pop($sql) ?? [null, null];
        if ($start !== null) {
            $duration = $clock->now() - $start;
            $times['sql'] = ($times['sql'] ?? 0) + $duration;
            if ($open !== null && $duration >= 1_000_000 && $stacks < 50) {
                $stacks++;
                $base = defined('BP') ? BP . '/' : '';
                $lines = [];
                foreach (debug_backtrace(DEBUG_BACKTRACE_IGNORE_ARGS, 52) as $frame) {
                    $file = $frame['file'] ?? '';
                    if ($file === __FILE__ || ($file === '' && str_contains($frame['function'], '{closure')) || str_starts_with($frame['class'] ?? '', 'OpenTelemetry\\')) {
                        continue;
                    }
                    $call = ($frame['class'] ?? '') . ($frame['type'] ?? '') . $frame['function'];
                    $lines[] = $file === '' ? $call : sprintf('%s at %s:%d', $call, str_replace($base, '', $file), $frame['line'] ?? 0);
                }
                $open[0]->setAttribute('code.stacktrace', implode("\n", array_slice($lines, 0, 50)));
            }
        }
        $close($open, $exception);
    };
    hook(PDOStatement::class, 'execute', pre: static fn (PDOStatement $s) => $statement($s->queryString), post: $statementEnd);
    hook(PDO::class, 'query', pre: static fn ($pdo, array $params) => $statement((string) ($params[0] ?? '')), post: $statementEnd);
    hook(PDO::class, 'exec', pre: static fn ($pdo, array $params) => $statement((string) ($params[0] ?? '')), post: $statementEnd);

    // Redis of the cache, the page cache and the sessions: Credis_Client
    // calls phpredis or its own socket client through __call.
    $redis = [];
    hook('Credis_Client', '__call', pre: static function ($object, array $params) use ($client, $clock, &$redis): void {
        $command = strtoupper((string) ($params[0] ?? ''));
        $redis[] = [$clock->now(), $client('redis', 'redis ' . $command, [
            'db.system.name' => 'redis',
            'db.operation.name' => $command,
        ])];
    }, post: static function ($object, array $params, $result, ?Throwable $exception) use ($close, $clock, &$redis, &$times): void {
        [$start, $open] = array_pop($redis) ?? [null, null];
        if ($start !== null) {
            $times['redis'] = ($times['redis'] ?? 0) + $clock->now() - $start;
        }
        $close($open, $exception);
    });

    // OpenSearch.
    $search = [];
    foreach (['query', 'bulkQuery', 'suggest'] as $call) {
        hook('Magento\\OpenSearch\\Model\\SearchClient', $call, pre: static function ($object, array $params) use ($client, $enter, $call, &$search): void {
            $key = $enter('search.' . $call, $object);
            $search[] = [$key, $key === null ? null : $client('search', 'opensearch ' . $call, ['db.system.name' => 'opensearch', 'db.operation.name' => $call])];
        }, post: static function ($object, array $params, $result, ?Throwable $exception) use ($close, $leave, &$search): void {
            [$key, $open] = array_pop($search) ?? [null, null];
            $leave($key);
            $close($open, $exception);
        });
    }

    // GraphQL: the operation names the server span. Magento has parsed the
    // query for its own logger.
    hook('Magento\\GraphQl\\Model\\Query\\Logger\\LoggerPool', 'execute', pre: static function ($object, array $params) use ($root, $method, &$named): void {
        $details = $params[0] ?? [];
        if (!is_array($details)) {
            return;
        }
        $operation = (string) ($details['GraphQlTopLevelOperationName'] ?? '');
        $root->updateName(sprintf('%s graphql %s', $method, $operation !== '' ? $operation : '(anonymous)'));
        $named = true;
        $root->setAttributes([
            'graphql.operation.name' => $operation !== '' ? $operation : null,
            'graphql.operation.type' => ($details['GraphQlHasMutation'] ?? '') === 'yes' ? 'mutation' : 'query',
            'graphql.operation.names' => isset($details['GraphQlOperationNames']) ? (string) $details['GraphQlOperationNames'] : null,
            'graphql.operation.count' => isset($details['GraphQlNumberOfOperations']) ? (int) $details['GraphQlNumberOfOperations'] : null,
        ]);
    });
    // A REST call is named by the route of webapi.xml that matched, such as `POST rest /V1/products/:sku/media`.
    hook('Magento\\Webapi\\Controller\\Rest\\Router', 'match', post: static function ($object, array $params, $route) use ($root, $method, &$named): void {
        if (!is_object($route) || !method_exists($route, 'getRoutePath')) {
            return;
        }
        $named = true;
        $root->updateName(sprintf('%s rest %s', $method, $route->getRoutePath()));
        $root->setAttribute('code.function.name', $route->getServiceClass() . '::' . $route->getServiceMethod());
    });
    hook('Magento\\Framework\\GraphQl\\Query\\QueryProcessor', 'process', post: static function ($object, array $params, $result, ?Throwable $exception) use ($root): void {
        $errors = is_array($result) ? ($result['errors'] ?? []) : [];
        foreach (array_slice($errors, 0, 20) as $error) {
            $root->addEvent('graphql.error', [
                'message' => substr((string) ($error['message'] ?? ''), 0, 500),
                'path' => implode('.', (array) ($error['path'] ?? [])),
                'category' => (string) ($error['extensions']['category'] ?? ''),
            ]);
        }
        if ($errors) {
            $root->setAttribute('graphql.error.count', count($errors));
        }
    });

    // GraphQL resolvers: one span per resolver, at most 3 per field. A
    // deferred value ends its span when it resolves.
    $resolvers = [];
    $fields = [];
    hook('Magento\\Framework\\GraphQl\\Query\\ResolverInterface', 'resolve', pre: static function ($object, array $params, string $class) use ($client, $enter, &$resolvers, &$fields): void {
        $key = $enter('resolver', $object);
        if ($key === null) {
            $resolvers[] = [null, null];
            return;
        }
        $info = $params[2] ?? null;
        $field = is_object($info) ? ($info->parentType->name ?? '?') . '.' . ($info->fieldName ?? '?') : $class;
        $fields[$field] = ($fields[$field] ?? 0) + 1;
        $resolvers[] = [$key, $fields[$field] <= 3
            ? $client('resolver', $field, ['graphql.field.path' => $field, 'code.function.name' => preg_replace('/\\\\Interceptor$/', '', get_class($object)) . '::resolve'])
            : null];
    }, post: static function ($object, array $params, $result, ?Throwable $exception) use ($close, $leave, &$resolvers): void {
        [$key, $open] = array_pop($resolvers) ?? [null, null];
        $leave($key);
        if ($open !== null && $exception === null && $result instanceof GraphQL\Executor\Promise\Adapter\SyncPromise) {
            [$span, $scope] = $open;
            $scope->detach();
            $result->then(static function ($value) use ($span) {
                $span->end();
                return $value;
            }, static function (Throwable $error) use ($span) {
                $span->recordException($error);
                $span->setStatus(StatusCode::STATUS_ERROR, $error->getMessage());
                $span->end();
                throw $error;
            });
            return;
        }
        $close($open, $exception);
    });

    // Events, observers and templates: a count each, and a span for each call
    // that takes longer than 5 ms.
    $slow = static function (string $kind, string $name, int $start) use ($tracer, $clock, $limits, &$counts, &$times, &$spans): void {
        $end = $clock->now();
        $times[$kind] = ($times[$kind] ?? 0) + $end - $start;
        if ($end - $start < 5_000_000) {
            return;
        }
        $counts['slow'] = ($counts['slow'] ?? 0) + 1;
        if ($counts['slow'] > $limits['slow']) {
            return;
        }
        $spans++;
        $tracer->spanBuilder($name)->setStartTimestamp($start)->setAttribute('magento.kind', $kind)->startSpan()->end($end);
    };
    $measured = [
        ['Magento\\Framework\\Event\\Manager', 'dispatch', 'event', static fn (array $p) => 'event ' . ($p[0] ?? '?')],
        ['Magento\\Framework\\Event\\InvokerInterface', 'dispatch', 'observer', static fn (array $p) => 'observer ' . ($p[0]['name'] ?? $p[0]['instance'] ?? '?')],
        ['Magento\\Framework\\View\\Element\\Template', 'fetchView', 'template', static fn (array $p) => 'template ' . preg_replace('#^.*/(?:vendor|app/code|app/design)/#', '', (string) ($p[0] ?? '?'))],
    ];
    foreach ($measured as [$hookClass, $hookMethod, $kind, $name]) {
        $stack = [];
        hook($hookClass, $hookMethod, pre: static function ($object, array $params) use ($enter, $clock, $kind, &$stack, &$counts): void {
            $key = $enter($kind, $object);
            if ($key === null) {
                $stack[] = null;
                return;
            }
            $counts[$kind] = ($counts[$kind] ?? 0) + 1;
            $stack[] = [$key, $clock->now()];
        }, post: static function ($object, array $params) use ($slow, $leave, $kind, $name, &$stack): void {
            $entry = array_pop($stack);
            if ($entry !== null) {
                $leave($entry[0]);
                $slow($kind, $name($params), $entry[1]);
            }
        });
    }

    // Before the server span ends: the route names a span that GraphQL did
    // not name, and the counts and times go on the server span.
    register_shutdown_function(static function () use ($root, $method, &$named, &$counts, &$times, &$spans, $limits): void {
        if (!$named) {
            try {
                $request = Magento\Framework\App\ObjectManager::getInstance()->get(Magento\Framework\App\RequestInterface::class);
                $action = method_exists($request, 'getFullActionName') ? (string) $request->getFullActionName() : '';
                if ($action !== '' && $action !== '__') {
                    $root->updateName($method . ' ' . $action);
                    $root->setAttribute('magento.full_action_name', $action);
                }
            } catch (Throwable) {
            }
        }
        foreach ($counts as $kind => $count) {
            $root->setAttribute("magento.$kind.count", $count);
            if (isset($limits[$kind]) && $count > $limits[$kind] && $kind !== 'slow') {
                $root->setAttribute("magento.$kind.spans_dropped", $count - $limits[$kind]);
            }
        }
        foreach ($times as $kind => $ns) {
            $root->setAttribute("magento.$kind.duration_ms", round($ns / 1e6, 1));
        }
        $root->setAttribute('magento.spans', $spans);
    });
};
