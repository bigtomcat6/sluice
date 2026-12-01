"""Task A/B: HARD_AUDIT CJ2 strict canonical JSON.

Approved canonical form (settled requirements, Task A):

* UTF-8, no BOM, zero whitespace, no trailing bytes/LF
* object keys sorted by ASCII code point; duplicate keys rejected at parse,
  before any canonicalization can discard information
* arrays keep their fixed order
* only unsigned canonical decimal integers ``0..2**53-1``; no ``-``, ``-0``,
  leading zero, float, exponent, ``NaN`` or ``Infinity``
* ``true``/``false``/``null`` are valid but a boolean is never an integer
* ``/`` is unescaped; escaping is exact-minimal (``\\b \\f \\n \\r \\t``,
  ``\\"``, ``\\\\``, ``\\u00xx`` for other C0 controls; non-ASCII raw)
* raw input must equal the re-encoding of the decoded value

Bounds are enforced *before* or *during* parsing so that hostile input cannot
force unbounded allocation: input byte size, nesting depth, string byte size,
and numeric digit count.
"""
from __future__ import annotations

from typing import Any

from .errors import E_BOUNDS, E_CANONICAL, HAIError

# Approved bounds.
MAX_DEPTH = 32
MAX_INPUT_BYTES = 2097152
MAX_STRING_BYTES = 262144
MAX_DIGITS = 16
MAX_INT = (1 << 53) - 1

_DIGITS = frozenset("0123456789")
_HEXDIGITS = frozenset("0123456789abcdefABCDEF")
_SIMPLE_ESCAPES = {
    '"': '"',
    "\\": "\\",
    "/": "/",
    "b": "\b",
    "f": "\f",
    "n": "\n",
    "r": "\r",
    "t": "\t",
}
_ESCAPE_OUT = {
    '"': '\\"',
    "\\": "\\\\",
    "\b": "\\b",
    "\f": "\\f",
    "\n": "\\n",
    "\r": "\\r",
    "\t": "\\t",
}


# ------------------------------------------------------------------ encoder ---
def _escape_string(value: str) -> str:
    out = ['"']
    for ch in value:
        mapped = _ESCAPE_OUT.get(ch)
        if mapped is not None:
            out.append(mapped)
        elif ch < " ":
            out.append("\\u%04x" % ord(ch))
        else:
            out.append(ch)
    out.append('"')
    return "".join(out)


def _encode(value: Any, depth: int, max_string_bytes: int) -> str:
    if depth > MAX_DEPTH:
        raise HAIError(E_BOUNDS)
    if value is None:
        return "null"
    if value is True:
        return "true"
    if value is False:
        return "false"
    if isinstance(value, int):
        if value < 0:
            raise HAIError(E_CANONICAL)  # negative forbidden
        if value > MAX_INT:
            raise HAIError(E_BOUNDS)
        return str(value)
    if isinstance(value, float):
        # Includes NaN and Infinity: never permitted in canonical form.
        raise HAIError(E_CANONICAL)
    if isinstance(value, str):
        if len(value.encode("utf-8")) > max_string_bytes:
            raise HAIError(E_BOUNDS)
        return _escape_string(value)
    if isinstance(value, (list, tuple)):
        if depth >= MAX_DEPTH:
            raise HAIError(E_BOUNDS)
        return "[" + ",".join(_encode(item, depth + 1, max_string_bytes) for item in value) + "]"
    if isinstance(value, dict):
        if depth >= MAX_DEPTH:
            raise HAIError(E_BOUNDS)
        for key in value:
            if not isinstance(key, str):
                raise HAIError(E_CANONICAL)
        parts = []
        for key in sorted(value.keys(), key=lambda k: k.encode("utf-8")):
            parts.append(
                _encode(key, depth + 1, max_string_bytes)
                + ":"
                + _encode(value[key], depth + 1, max_string_bytes)
            )
        return "{" + ",".join(parts) + "}"
    raise HAIError(E_CANONICAL)


def dumps(value: Any, *, max_depth: int = MAX_DEPTH, max_string_bytes: int = MAX_STRING_BYTES) -> bytes:
    """Return the canonical UTF-8 bytes of ``value`` or raise ``HAIError``.

    ``max_string_bytes`` is an explicit parser context: standalone documents use
    the document bound (262144), while the wire envelope must allow the Base64
    body bound (349528) for its ``data_base64`` members.
    """
    return _encode(value, 0, max_string_bytes).encode("utf-8")


# ------------------------------------------------------------------ decoder ---
class _Parser:
    __slots__ = ("text", "i", "n", "max_depth", "max_string_bytes")

    def __init__(self, text: str, max_depth: int, max_string_bytes: int) -> None:
        self.text = text
        self.i = 0
        self.n = len(text)
        self.max_depth = max_depth
        self.max_string_bytes = max_string_bytes

    def _err(self, code: str = E_CANONICAL) -> HAIError:
        return HAIError(code)

    def parse(self) -> Any:
        if self.n == 0:
            raise self._err()
        value = self._value(0)
        if self.i != self.n:
            raise self._err()
        return value

    def _peek(self) -> str | None:
        return self.text[self.i] if self.i < self.n else None

    def _value(self, depth: int) -> Any:
        if depth > self.max_depth:
            raise self._err(E_BOUNDS)
        ch = self._peek()
        if ch is None:
            raise self._err()
        if ch == "{":
            return self._object(depth)
        if ch == "[":
            return self._array(depth)
        if ch == '"':
            return self._string()
        if ch == "t":
            self._literal("true")
            return True
        if ch == "f":
            self._literal("false")
            return False
        if ch == "n":
            self._literal("null")
            return None
        if ch in _DIGITS:
            return self._number()
        raise self._err()

    def _literal(self, word: str) -> None:
        if self.text[self.i : self.i + len(word)] != word:
            raise self._err()
        self.i += len(word)

    def _object(self, depth: int) -> dict[str, Any]:
        if depth >= self.max_depth:
            raise self._err(E_BOUNDS)
        self.i += 1  # consume '{'
        result: dict[str, Any] = {}
        if self._peek() == "}":
            self.i += 1
            return result
        while True:
            if self._peek() != '"':
                raise self._err()
            key = self._string()
            if key in result:
                # Duplicate rejected before canonicalization loses information.
                raise self._err()
            if self._peek() != ":":
                raise self._err()
            self.i += 1
            result[key] = self._value(depth + 1)
            ch = self._peek()
            if ch == ",":
                self.i += 1
                continue
            if ch == "}":
                self.i += 1
                return result
            raise self._err()

    def _array(self, depth: int) -> list[Any]:
        if depth >= self.max_depth:
            raise self._err(E_BOUNDS)
        self.i += 1  # consume '['
        result: list[Any] = []
        if self._peek() == "]":
            self.i += 1
            return result
        while True:
            result.append(self._value(depth + 1))
            ch = self._peek()
            if ch == ",":
                self.i += 1
                continue
            if ch == "]":
                self.i += 1
                return result
            raise self._err()

    def _string(self) -> str:
        # self.text[self.i] == '"'
        self.i += 1
        out: list[str] = []
        while True:
            if self.i >= self.n:
                raise self._err()
            ch = self.text[self.i]
            if ch == '"':
                self.i += 1
                break
            if ch == "\\":
                self.i += 1
                if self.i >= self.n:
                    raise self._err()
                esc = self.text[self.i]
                self.i += 1
                mapped = _SIMPLE_ESCAPES.get(esc)
                if mapped is not None:
                    out.append(mapped)
                    continue
                if esc != "u":
                    raise self._err()
                if self.i + 4 > self.n:
                    raise self._err()
                hex4 = self.text[self.i : self.i + 4]
                if any(c not in _HEXDIGITS for c in hex4):
                    raise self._err()
                self.i += 4
                code = int(hex4, 16)
                if 0xD800 <= code <= 0xDBFF:
                    # High surrogate: require a following low surrogate.
                    if self.text[self.i : self.i + 2] != "\\u":
                        raise self._err()
                    low_hex = self.text[self.i + 2 : self.i + 6]
                    if len(low_hex) != 4 or any(c not in _HEXDIGITS for c in low_hex):
                        raise self._err()
                    low = int(low_hex, 16)
                    if not (0xDC00 <= low <= 0xDFFF):
                        raise self._err()
                    self.i += 6
                    out.append(chr(0x10000 + ((code - 0xD800) << 10) + (low - 0xDC00)))
                elif 0xDC00 <= code <= 0xDFFF:
                    raise self._err()
                else:
                    out.append(chr(code))
                continue
            if ch < " ":
                raise self._err()
            out.append(ch)
            self.i += 1
        value = "".join(out)
        if len(value.encode("utf-8")) > self.max_string_bytes:
            raise self._err(E_BOUNDS)
        return value

    def _number(self) -> int:
        start = self.i
        while self.i < self.n and self.text[self.i] in _DIGITS:
            self.i += 1
        token = self.text[start : self.i]
        if not token:
            raise self._err()
        if len(token) > 1 and token[0] == "0":
            raise self._err()  # leading zero
        if len(token) > MAX_DIGITS:
            raise self._err(E_BOUNDS)
        value = int(token)
        if value > MAX_INT:
            raise self._err(E_BOUNDS)
        # A number immediately followed by '.' or 'e' is a float/exponent form.
        nxt = self._peek()
        if nxt is not None and nxt in ".eE":
            raise self._err()
        return value


def loads(
    data: bytes,
    *,
    max_bytes: int = MAX_INPUT_BYTES,
    max_depth: int = MAX_DEPTH,
    max_string_bytes: int = MAX_STRING_BYTES,
) -> Any:
    """Decode canonical JSON bytes, raising ``HAIError`` on any deviation.

    ``max_bytes`` and ``max_string_bytes`` are explicit parser contexts so the
    wire envelope can be parsed under its own (larger) bounds.
    """
    if not isinstance(data, bytes):
        raise HAIError(E_CANONICAL)
    if len(data) > max_bytes:
        raise HAIError(E_BOUNDS)
    if data.startswith(b"\xef\xbb\xbf"):
        raise HAIError(E_CANONICAL)
    try:
        text = data.decode("utf-8", "strict")
    except UnicodeDecodeError:
        raise HAIError(E_CANONICAL) from None
    value = _Parser(text, max_depth, max_string_bytes).parse()
    if dumps(value, max_string_bytes=max_string_bytes) != data:
        raise HAIError(E_CANONICAL)
    return value


def reencode_equals(data: bytes, **kw: Any) -> bool:
    """True only when ``data`` is already in exact canonical form."""
    try:
        loads(data, **kw)
    except HAIError:
        return False
    return True
