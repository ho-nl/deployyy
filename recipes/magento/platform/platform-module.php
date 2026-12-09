<?php
// The module Deployyy_Platform: the configuration of Magento that the platform
// needs (README, "Configuration check" and "Logs").
//   - The plugin `configHash` (Magento\Deploy\Model\Plugin\ConfigChangeDetector)
//     is off: it answers each request with "The configuration file has changed"
//     while the configuration hash of app/etc differs from the database. The
//     image has the label app.deployyy.config-check=off.
//   - Each log record of Magento\Framework\Logger\Monolog and of each handler
//     of type Magento\Framework\Logger\Handler\Base or a subclass, such as the
//     log of a payment module, is one JSON line on stderr. A project with
//     graycore/magento2-stdlogging keeps that module for Monolog.
//
//   php platform-module.php install  before setup:di:compile, in the project root
//   php platform-module.php verify   after it: exits 1 while configHash runs in any area

const MODULE = 'Deployyy_Platform';
const MODULE_DIR = 'app/code/Deployyy/Platform';
const PLUGIN = 'configHash';

function fail(string $message): never
{
    fwrite(STDERR, "config check: $message\n");
    exit(1);
}

function install(): void
{
    $files = [
        'registration.php' => <<<'PHP'
            <?php
            // Added by the deployyy platform build (.platform/platform-module.php).
            \Magento\Framework\Component\ComponentRegistrar::register(
                \Magento\Framework\Component\ComponentRegistrar::MODULE,
                'Deployyy_Platform',
                __DIR__
            );

            PHP,
        'etc/module.xml' => <<<'XML'
            <?xml version="1.0"?>
            <!-- Added by the deployyy platform build (.platform/platform-module.php). -->
            <config xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
                    xsi:noNamespaceSchemaLocation="urn:magento:framework:Module/etc/module.xsd">
                <module name="Deployyy_Platform">
                    <sequence>
                        <module name="Magento_Deploy"/>
                    </sequence>
                </module>
            </config>

            XML,
        // Global area: Magento_Deploy declares the plugin there only, and the
        // frontend, adminhtml, graphql and webapi areas inherit it.
        'etc/di.xml' => <<<'XML'
            <?xml version="1.0"?>
            <!-- Added by the deployyy platform build (.platform/platform-module.php). -->
            <config xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
                    xsi:noNamespaceSchemaLocation="urn:magento:framework:ObjectManager/etc/config.xsd">
                <type name="Magento\Framework\App\FrontControllerInterface">
                    <plugin name="configHash" disabled="true"/>
                </type>
                <type name="Magento\Framework\Logger\Handler\Base">
                    <plugin name="deployyyStderr" type="Deployyy\Platform\Log\FileToStderr"/>
                </type>
            %LOG%</config>

            XML,
        'Log/Stderr.php' => <<<'PHP'
            <?php
            // Added by the deployyy platform build (.platform/platform-module.php).
            namespace Deployyy\Platform\Log;

            use Magento\Framework\App\DeploymentConfig;
            use Monolog\Formatter\JsonFormatter;
            use Monolog\Handler\StreamHandler;

            /**
             * Each log record as one JSON line on stderr, at the level of Magento's own
             * file log: debug with dev/debug/debug_logging, else info. The first handler
             * that takes a record ends it, so a record shows once.
             */
            class Stderr extends StreamHandler
            {
                public function __construct(DeploymentConfig $deploymentConfig)
                {
                    $debug = false;
                    if ($deploymentConfig->isAvailable()) {
                        $value = $deploymentConfig->get('dev/debug/debug_logging');
                        $debug = $value === null ? $deploymentConfig->get('MAGE_MODE') !== 'production' : (bool) $value;
                    }
                    parent::__construct('php://stderr', $debug ? 'debug' : 'info', false);
                    $formatter = new JsonFormatter();
                    $formatter->includeStacktraces(true);
                    $this->setFormatter($formatter);
                }

                /** Writes a record that another handler took, at the level of that handler. */
                public function writeRecord($record): void
                {
                    $record['formatted'] = $this->getFormatter()->format($record);
                    $this->write($record);
                }
            }

            PHP,
        // handle(), because write() is protected from Monolog 3 on (Magento 2.4.8).
        'Log/FileToStderr.php' => <<<'PHP'
            <?php
            // Added by the deployyy platform build (.platform/platform-module.php).
            namespace Deployyy\Platform\Log;

            use Magento\Framework\Logger\Handler\Base;

            /**
             * Each record of a file handler of type Base or a subclass goes to stderr in
             * place of its file in var/log.
             */
            class FileToStderr
            {
                public function __construct(private Stderr $stderr)
                {
                }

                public function aroundHandle(Base $subject, callable $proceed, $record): bool
                {
                    if (!$subject->isHandling($record)) {
                        return false;
                    }
                    $this->stderr->writeRecord($record);
                    return $subject->getBubble() === false;
                }
            }

            PHP,
    ];
    $log = is_dir('vendor/graycore/magento2-stdlogging') ? '' : <<<'XML'
            <preference for="Magento\Framework\Logger\Handler\Base" type="Deployyy\Platform\Log\Stderr"/>
            <type name="Magento\Framework\Logger\Monolog">
                <arguments>
                    <argument name="handlers" xsi:type="array">
                        <item name="system" xsi:type="object">Deployyy\Platform\Log\Stderr</item>
                        <item name="debug" xsi:type="object">Monolog\Handler\NullHandler</item>
                    </argument>
                </arguments>
            </type>

        XML;
    $files['etc/di.xml'] = str_replace('%LOG%', $log, $files['etc/di.xml']);
    foreach ($files as $name => $content) {
        $path = MODULE_DIR . '/' . $name;
        if (!is_dir(dirname($path)) && !mkdir(dirname($path), 0755, true)) {
            fail("cannot create " . dirname($path));
        }
        file_put_contents($path, $content);
    }

    // Enabled in config.php, so the project's composer.lock is not touched. An
    // explicit 0 there stays, and verify fails the build.
    $config = 'app/etc/config.php';
    $c = is_file($config) ? include $config : [];
    if (!isset($c['modules'])) {
        fail("$config has no module list");
    }
    if (array_key_exists(MODULE, $c['modules'])) {
        fwrite(STDERR, MODULE . ": kept at {$c['modules'][MODULE]} from config.php\n");
        return;
    }
    $c['modules'][MODULE] = 1;
    file_put_contents($config, "<?php\nreturn " . var_export($c, true) . ";\n");
    fwrite(STDERR, MODULE . ": enabled\n");
}

function verify(string $root): void
{
    // setup:di:compile writes each area's plugin list to
    // generated/metadata/<sorted scopes, |-separated>|plugin-list.php as
    // [plugins, inherited, processed]; `processed` names the plugins each
    // method runs.
    $files = glob("$root/generated/metadata/*plugin-list.php") ?: [];
    $areas = [];
    foreach ($files as $file) {
        $areas[] = basename($file);
        [, , $processed] = include $file;
        foreach ($processed as $call => $listeners) {
            foreach ($listeners as $names) {
                if (in_array(PLUGIN, (array) $names, true)) {
                    fail("plugin " . PLUGIN . " runs on $call in " . basename($file) . ". Is " . MODULE . " enabled in app/etc/config.php?");
                }
            }
        }
    }
    foreach (['frontend', 'graphql', 'webapi_rest', 'adminhtml'] as $area) {
        if (!preg_grep("/^(.+\\|)?$area\\|.*plugin-list\\.php$/", $areas)) {
            fail("no compiled plugin list for the $area area in $root/generated/metadata");
        }
    }
    echo "config check: plugin " . PLUGIN . " disabled in " . count($files) . " areas\n";
}

match ($argv[1] ?? '') {
    'install' => install(),
    'verify' => verify($argv[2] ?? getcwd()),
    default => fail("usage: platform-module.php install|verify [root]"),
};
