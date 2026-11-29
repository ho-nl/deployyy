<?php
/**
 * PLATFORM BUILD CHECK: every patch file in the patch folders is actually applied.
 *
 * The patch folders are patches/ and each folder in `extra.patches-search` of
 * composer.json (one folder or a list).
 *
 * `php .platform/check-patches.php copy <target>`, from the project root,
 * copies the patch folders, the `extra.patches-file` files and the local
 * `extra.patches` sources to the same paths below <target>. The recipe
 * Dockerfile copies them into the build before `composer install`, because
 * vaimo/composer-patches skips a patch whose file is not there yet.
 *
 * `php .platform/check-patches.php`, from the project root, runs right after
 * `composer install`. It fails the build, naming the file, when a *.patch in a
 * patch folder did not reach the installed code.
 *
 * Why: vaimo/composer-patches can skip a patch without failing. A patch only
 * found by the `extra.patches-search` folder scan is silently dropped when
 *   - its header names no target package (@package), or names one that is not
 *     installed (e.g. magento/* on Mage-OS, where the code is mage-os/*), or
 *   - the target is a branch install (dev-main, a VCS package): the scan
 *     gives every patch an implicit `@version >=0.0.0`, which a branch
 *     version never satisfies.
 * The build then says "Nothing to patch", stays green, and ships an
 * unpatched image (deployyy-operator#276). vaimo's own bookkeeping
 * (`composer patch:list`, `patches_applied` in installed.json) is not proof
 * either: it reported a patched branch install as NEW. So this check looks at
 * the code on disk: a patch is applied when it reverses cleanly
 * (`patch -R`) in a copy of the files of its target. The check reverses the
 * patches of one file one after the other, in the order that works.
 *
 * Target per file: its `extra.patches` declaration (composer.json, or a
 * `patches-file` it names) wins; otherwise the vaimo header (@package, or its
 * aliases @target/@module/@targets). A `@type bundle` patch targets several
 * packages. vaimo's `@cwd` and `@level` give the folder and the path level. A file that is in a patch folder on purpose
 * but must not be applied carries `@skip` in its header (vaimo's own flag);
 * vaimo's dev-only patches (`@type dev`) are skipped too, the build installs --no-dev.
 */

$root = getcwd();
$composer = json_decode((string) @file_get_contents($root . '/composer.json'), true) ?: [];
$extra = $composer['extra'] ?? [];

// A path of composer.json inside the project, relative to its root, or null.
$local = function ($path) {
    if (!is_string($path) || $path === '' || $path[0] === '/' || preg_match('#^[a-z]+://#i', $path) || str_contains($path, '..')) {
        return null;
    }
    $path = trim(preg_replace('#^(\./)+#', '', $path), '/');
    return $path === '' ? null : $path;
};

$folders = [];
foreach (array_merge(['patches'], (array) ($extra['patches-search'] ?? [])) as $folder) {
    if (($path = $local($folder)) !== null) {
        $folders[$path] = true;
    } else {
        echo "Patch folder $folder is outside the project: the build has no copy of it\n";
    }
}

// Explicit declarations: path => package.
$declared = [];
$collect = function ($patches) use (&$declared, $local) {
    foreach ((array) $patches as $package => $defs) {
        foreach ((array) $defs as $label => $def) {
            $source = $local(is_string($def) ? $def : ($def['source'] ?? $def['url'] ?? null));
            if ($source !== null) {
                $declared[$source] = $package;
            }
        }
    }
};
$collect($extra['patches'] ?? []);
$patchesFiles = array_filter(array_map($local, (array) ($extra['patches-file'] ?? [])), 'is_string');
foreach ($patchesFiles as $patchesFile) {
    $json = is_file($root . '/' . $patchesFile)
        ? json_decode((string) file_get_contents($root . '/' . $patchesFile), true)
        : null;
    $collect($json['patches'] ?? []);
}

if (($argv[1] ?? null) === 'copy') {
    $target = $argv[2];
    if (!is_dir($target) && !mkdir($target, 0777, true)) {
        exit(1);
    }
    // A declared source below vendor/ arrives with its package.
    $sources = array_filter(array_keys($declared), fn ($path) => strncmp($path, 'vendor/', 7) !== 0);
    foreach (array_unique(array_merge(array_keys($folders), $patchesFiles, $sources)) as $path) {
        if (!file_exists("$root/$path")) {
            continue;
        }
        passthru('mkdir -p ' . escapeshellarg(dirname("$target/$path")) . ' && cp -a ' . escapeshellarg("$root/$path") . ' ' . escapeshellarg("$target/$path"), $code);
        if ($code !== 0) {
            exit($code);
        }
        echo "Patches for the dependency step: $path\n";
    }
    exit(0);
}

$files = [];
foreach (array_keys($folders) as $folder) {
    if (!is_dir("$root/$folder")) {
        continue;
    }
    $it = new RecursiveIteratorIterator(new RecursiveDirectoryIterator("$root/$folder", FilesystemIterator::SKIP_DOTS));
    foreach ($it as $f) {
        if ($f->isFile() && preg_match('/\.patch$/i', $f->getFilename())) {
            $files[] = substr($f->getPathname(), strlen($root) + 1);
        }
    }
}
$files = array_unique($files);
sort($files);

if (!$files) {
    exit(0);
}

// Installed packages: name => install directory.
$installed = json_decode((string) @file_get_contents($root . '/vendor/composer/installed.json'), true) ?: [];
$installDirs = [];
$installVersions = [];
foreach ($installed['packages'] ?? $installed as $p) {
    if (isset($p['name'], $p['install-path'])) {
        $installDirs[$p['name']] = realpath($root . '/vendor/composer/' . $p['install-path']) ?: null;
        $installVersions[$p['name']] = $p['version'] ?? '';
    }
}
if (isset($composer['name'])) {
    $installDirs[$composer['name']] = $root;
}

// The same two tools vaimo applies with, in its order.
$patchBin = trim((string) shell_exec('command -v patch 2>/dev/null'));
$gitBin = trim((string) shell_exec('command -v git 2>/dev/null'));
if ($patchBin === '' && $gitBin === '') {
    fwrite(STDERR, "FATAL: check-patches.php needs `patch` or `git` to verify the patch folders. Install one of them in the image.\n");
    exit(1);
}

$failures = [];
$checks = [];
foreach ($files as $file) {
    $contents = str_replace("\r\n", "\n", (string) file_get_contents($root . '/' . $file));

    // vaimo's header: everything before the first ---/+++ line.
    $tags = [];
    $paths = [];
    $body = false;
    foreach (explode("\n", $contents) as $line) {
        if (strncmp($line, '--- ', 4) === 0 || strncmp($line, '+++ ', 4) === 0) {
            $body = true;
            $path = explode("\t", substr($line, 4))[0];
            if ($path !== '/dev/null') {
                $paths[$path] = true;
            }
        } elseif (!$body && preg_match('/^@([a-z-]+)\s*(.*)$/i', $line, $m)) {
            $tags[strtolower($m[1])] = trim($m[2]);
        }
    }

    if (array_key_exists('skip', $tags)) {
        echo "patch $file: @skip, not checked\n";
        continue;
    }
    $types = explode(',', strtolower(str_replace(' ', '', $tags['type'] ?? '')));
    if (array_intersect($types, ['dev', 'developer', 'development', 'develop'])) {
        echo "patch $file: dev-only, not checked. The build runs composer install --no-dev.\n";
        continue;
    }
    $bundle = in_array('bundle', $types, true);

    $package = $declared[$file] ?? null;
    if ($package === null) {
        foreach (['package', 'target', 'module', 'targets'] as $tag) {
            if (!empty($tags[$tag])) {
                $package = trim(explode(':', $tags[$tag])[0]);
                break;
            }
        }
    }
    if ($bundle) {
        $package = '*';
    }
    if ($package === null || $package === '') {
        $failures[] = "$file: no target package. Declare it in extra.patches of composer.json.";
        continue;
    }

    // vaimo's @version: `<constraint>` for the target package, or `<package>:<constraint>`.
    // vaimo skips a patch whose constraint the installed version does not meet, such as the
    // patch of another Magento line in a shared patch folder.
    if (!empty($tags['version'])) {
        [$versionPackage, $constraint] = preg_match('#^([a-z0-9_.-]+/[a-z0-9_.-]+):(.+)$#i', $tags['version'], $m)
            ? [$m[1], trim($m[2])]
            : [$package, $tags['version']];
        if (!isset($installVersions[$versionPackage])) {
            $failures[] = "$file: @version names $versionPackage, which is not installed. Mage-OS core packages are mage-os/*, not magento/*.";
            continue;
        }
        if (!class_exists(\Composer\Semver\Semver::class) && is_file($root . '/vendor/autoload.php')) {
            require_once $root . '/vendor/autoload.php';
        }
        $installedVersion = $installVersions[$versionPackage];
        $matches = class_exists(\Composer\Semver\Semver::class)
            ? \Composer\Semver\Semver::satisfies($installedVersion, $constraint)
            : $installedVersion === $constraint;
        if (!$matches) {
            echo "patch $file: @version $versionPackage:$constraint, installed $installedVersion, not checked\n";
            continue;
        }
    }

    // vaimo's @cwd: the folder that the paths of the patch start from. A bundle targets
    // several packages, below vendor/ unless @cwd says otherwise.
    $cwd = strtolower($tags['cwd'] ?? ($package === '*' ? 'vendor' : 'install'));
    $dir = match (true) {
        $cwd === 'project' => $root,
        $cwd === 'vendor' || $package === '*' => realpath($root . '/vendor'),
        default => $installDirs[$package] ?? null,
    };
    if (!$dir) {
        $failures[] = "$file: target package $package is not installed. Mage-OS core packages are mage-os/*, not magento/*.";
        continue;
    }

    $checks[] = [
        'file' => $file,
        'dir' => $dir,
        'target' => $bundle ? 'its packages' : $package,
        'package' => $package,
        'levels' => isset($tags['level']) && ctype_digit($tags['level']) ? [(int) $tags['level']] : [1, 0, 2],
        'paths' => array_keys($paths),
    ];
}

// Applied = reverses cleanly. Patches can change the same file one after the other, so
// the check reverses them for real in a copy of the files they touch: each round reverses
// each patch that reverses cleanly now, until no patch is left or no patch reverses.
// -f, not -t: -t would treat a not-yet-applied patch as "reversed" and apply it forward.
$scratch = sys_get_temp_dir() . '/check-patches-' . getmypid();
foreach ($checks as $check) {
    foreach ($check['levels'] as $level) {
        foreach ($check['paths'] as $path) {
            $relative = implode('/', array_slice(explode('/', $path), $level));
            $source = $check['dir'] . '/' . $relative;
            if ($relative !== '' && is_file($source) && !is_file($scratch . $source)) {
                @mkdir(dirname($scratch . $source), 0777, true);
                copy($source, $scratch . $source);
            }
        }
    }
    @mkdir($scratch . $check['dir'], 0777, true);
}
$reverse = function (array $check, int $level, bool $dryRun) use ($patchBin, $gitBin, $root, $scratch) {
    $patch = escapeshellarg($root . '/' . $check['file']);
    $cmd = $patchBin !== ''
        ? sprintf('%s -R -f -s --no-backup-if-mismatch %s -p%d -i %s', escapeshellarg($patchBin), $dryRun ? '--dry-run' : '', $level, $patch)
        : sprintf('%s apply -R %s -p%d %s', escapeshellarg($gitBin), $dryRun ? '--check' : '', $level, $patch);
    exec(sprintf('cd %s && %s >/dev/null 2>&1', escapeshellarg($scratch . $check['dir']), $cmd), $out, $code);
    return $code === 0;
};
do {
    $progress = false;
    foreach ($checks as $i => $check) {
        foreach ($check['levels'] as $level) {
            if ($reverse($check, $level, true) && $reverse($check, $level, false)) {
                echo "patch {$check['file']}: applied to {$check['target']}\n";
                unset($checks[$i]);
                $progress = true;
                break;
            }
        }
    }
} while ($progress && $checks);
exec('rm -rf ' . escapeshellarg($scratch));

foreach ($checks as $check) {
    $file = $check['file'];
    $package = $check['package'];
    $failures[] = isset($declared[$file])
        ? "$file: declared for $package but not applied. Check that it matches the installed version of $package."
        : "$file: not applied to {$check['target']}. Declare it in extra.patches of composer.json.";
}

if ($failures) {
    fwrite(STDERR, "FATAL: patches in the patch folders that are not in the installed code:\n");
    foreach ($failures as $failure) {
        fwrite(STDERR, "  - $failure\n");
    }
    fwrite(STDERR, "Declare each patch in extra.patches of composer.json as package => {label: path}.\n"
        . "Add @skip to the header of a patch that must not be applied.\n");
    exit(1);
}
