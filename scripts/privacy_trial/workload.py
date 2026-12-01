"""Fixed synthetic workloads. Never persist the returned text or replies."""

def history():
    return ['Synthetic acceptance person Alice Example lives at 123 Fiction Lane. ' * 32] * 8


# Each command proves only its named layer. Test stdout is deliberately discarded.
OFFLINE = (
    ('component', ('go', 'test', './internal/privacy', '-count=1')),
    ('relay', ('go', 'test', './internal/gateway', '-run', '^TestPrivacy', '-count=1')),
    ('dispatcher_http', ('go', 'test', './internal/app', '-run', '^TestPrivacy', '-count=1')),
    ('installer_worker_cache', ('go', 'test', './internal/privacy/pii', '-count=1')),
    ('journal', ('go', 'test', './internal/privacy/journal', '-count=1')),
    ('control', ('go', 'test', './internal/control', '-run', 'Privacy|Masking', '-count=1')),
)
