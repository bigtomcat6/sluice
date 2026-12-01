"""Exact UTC instant parsing with integer-nanosecond precision.

``datetime`` truncates sub-microsecond fractions, which would silently lose the
7..9 digit precision the approved contract requires. All comparisons in the
verifier therefore use integer nanoseconds since the Unix epoch.
"""
from __future__ import annotations

import datetime as _dt
import re

from .errors import E_TIME_PRECISION, HAIError

NS_PER_SECOND = 1_000_000_000

_UTC_NS_RE = re.compile(r"\A([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]{1,9}))?Z\Z")
_EPOCH_ORDINAL = _dt.date(1970, 1, 1).toordinal()


def parse_utc_ns(value: str) -> int:
    """Parse an RFC3339 UTC instant to integer nanoseconds since epoch."""
    if not isinstance(value, str):
        raise HAIError(E_TIME_PRECISION)
    match = _UTC_NS_RE.fullmatch(value)
    if match is None:
        raise HAIError(E_TIME_PRECISION)
    year, month, day, hour, minute, second = (int(match.group(i)) for i in range(1, 7))
    if second > 59 or hour > 23 or minute > 59:
        raise HAIError(E_TIME_PRECISION)
    try:
        date = _dt.date(year, month, day)
    except ValueError:
        raise HAIError(E_TIME_PRECISION) from None
    fraction = match.group(7) or "0"
    nanos = int(fraction.ljust(9, "0"))
    days = date.toordinal() - _EPOCH_ORDINAL
    seconds = days * 86400 + hour * 3600 + minute * 60 + second
    return seconds * NS_PER_SECOND + nanos


def utc_weekday(value: str) -> int:
    """Return the ISO weekday (0=Monday) of an RFC3339 UTC instant."""
    match = _UTC_NS_RE.fullmatch(value) if isinstance(value, str) else None
    if match is None:
        raise HAIError(E_TIME_PRECISION)
    try:
        return _dt.date(int(match.group(1)), int(match.group(2)), int(match.group(3))).weekday()
    except ValueError:
        raise HAIError(E_TIME_PRECISION) from None
