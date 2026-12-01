#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
exec python3 -m release.cloud_post
