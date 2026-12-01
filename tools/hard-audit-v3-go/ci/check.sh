#!/bin/sh
# No inherited options, shell evaluation, or PATH tool discovery.
exec /usr/bin/env -i PATH=/usr/bin:/bin /usr/bin/python3 -I ci/check.py "$@"
