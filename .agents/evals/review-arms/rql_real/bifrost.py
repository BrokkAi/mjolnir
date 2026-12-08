"""Launch Bifrost with recorded settings and the study's resource scope."""
import os
import subprocess


# Bifrost reads RUSTUP_HOME and CARGO_HOME while resolving Rust toolchain and
# Cargo configuration (bifrost-rust-analysis: toolchain.rs and
# cargo_configuration_acquisition.rs).
BASE_ENV = frozenset({'PATH', 'HOME', 'LANG', 'TMPDIR', 'RUSTUP_HOME', 'CARGO_HOME'})


def allowed(key):
    return key in BASE_ENV or key.startswith('LC_') or key.startswith('BIFROST_')


def host_settings():
    # Freeze the non-Bifrost selectors as well, so an SSH daemon's different
    # PATH or Rust toolchain homes cannot change the live analyzer environment.
    return {key: value for key, value in os.environ.items() if allowed(key)}


def child_environment(cache, settings, default_budget):
    if not isinstance(settings, dict) or any(not isinstance(key, str) or not allowed(key)
                                             or not isinstance(value, str) for key, value in settings.items()):
        raise ValueError('invalid host Bifrost settings')
    env = dict(settings)
    env.update(BIFROST_CACHE_DIR=str(cache), BIFROST_CACHE_GC='0',
               BIFROST_OPEN_PACKS_OFFLINE='1', BIFROST_SEMANTIC_PACK_DOWNLOAD='off')
    env.setdefault('BIFROST_MCP_REQUEST_BUDGET_SECS', default_budget)
    return env


def command(binary, arguments, env, *, scoped=True):
    if not scoped:
        return [str(binary), *map(str, arguments)]
    # brief/PLAN-rql-census.md:196 requires a per-run scope, memory cap, and no swap.
    return ['systemd-run', '--user', '--scope', '-p', 'MemoryMax=48G', '-p', 'MemorySwapMax=0',
            'env', '-i', *(f'{key}={value}' for key, value in sorted(env.items())),
            str(binary), *map(str, arguments)]


def launch(binary, arguments, cache, settings, default_budget, **kwargs):
    env = child_environment(cache, settings, default_budget)
    # Only isolated tests set this: production always creates the study scope.
    scoped = os.environ.get('REVIEW_ARMS_TEST_UNSCOPED') != '1'
    argv = command(binary, arguments, env, scoped=scoped)
    # systemd-run needs the caller's user-bus environment. env -i gives its
    # child only the allowlist; direct test launches receive that list too.
    return subprocess.Popen(argv, env=None if scoped else env, **kwargs)
