"""Host-owned Bifrost settings shared by prewarm and the session proxy."""
import os

HOST_SETTINGS = (
    'BIFROST_OPEN_SEMANTIC_PACK_BUNDLE',
    'BIFROST_POLICY_PACK_ROOT',
    'BIFROST_OPEN_PACKS_DISABLE',
    'BIFROST_MCP_REQUEST_BUDGET_SECS',
)


def host_settings():
    return {key: os.environ[key] for key in HOST_SETTINGS if key in os.environ}


def child_environment(cache, settings, default_budget):
    if not isinstance(settings, dict) or any(key not in HOST_SETTINGS or not isinstance(value, str)
                                             for key, value in settings.items()):
        raise ValueError('invalid host Bifrost settings')
    env = {key: value for key, value in os.environ.items() if key not in HOST_SETTINGS}
    env.update(settings)
    env.update(BIFROST_CACHE_DIR=str(cache), BIFROST_CACHE_GC='0',
               BIFROST_OPEN_PACKS_OFFLINE='1', BIFROST_SEMANTIC_PACK_DOWNLOAD='off')
    env.setdefault('BIFROST_MCP_REQUEST_BUDGET_SECS', default_budget)
    return env
