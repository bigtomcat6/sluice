//! Experimental strict JSON duplicate-key scanner exposed as a C static
//! library.
//!
//! The scanner is a direct port of `internal/jsonstrict`'s byte scanner: it
//! validates one JSON value, rejects duplicate decoded object keys at every
//! nesting level, enforces the caller's depth/member/token budgets, and
//! distinguishes trailing data from malformed input. Only object keys are
//! decoded; scalar values are validated in place. The error is always a fixed
//! result code, never input text.
//!
//! `src/lib.rs` intentionally has no third-party dependencies. The generated
//! `staticlib` is linked into cgo only when the Go build uses
//! `-tags=sluice_jsonstrict_rust`.

use std::alloc::{GlobalAlloc, Layout, System};
use std::collections::HashSet;
use std::sync::atomic::{AtomicUsize, Ordering};

pub const ABI_VERSION: u32 = 1;

pub const RESULT_OK: u32 = 0;
pub const RESULT_DUPLICATE_KEY: u32 = 1;
pub const RESULT_TOO_DEEP: u32 = 2;
pub const RESULT_TOO_LARGE: u32 = 3;
pub const RESULT_TRAILING_VALUE: u32 = 4;
pub const RESULT_SYNTAX: u32 = 5;

const MAX_INLINE_KEYS: usize = 8;

/// Hard ceiling for the recursive scan, matching the Go scanner's `MaxDepth`.
/// The C ABI clamps caller-supplied limits to this so an arbitrary caller
/// cannot drive the recursion deeper than the shared contract allows.
const MAX_DEPTH: usize = 64;

/// The Rust heap is invisible to `go test -benchmem`. These counters let the Go
/// benchmark harness report allocator traffic separately. Reset/read are for a
/// single-threaded measurement; the atomics keep accounting safe if that
/// assumption is violated, but the reset boundaries would then overlap.
static LIVE_BYTES: AtomicUsize = AtomicUsize::new(0);
static PEAK_BYTES: AtomicUsize = AtomicUsize::new(0);
static TOTAL_BYTES: AtomicUsize = AtomicUsize::new(0);
static BASELINE_BYTES: AtomicUsize = AtomicUsize::new(0);

struct CountingAllocator;

fn record_alloc(size: usize) {
    TOTAL_BYTES.fetch_add(size, Ordering::Relaxed);
    let previous = LIVE_BYTES.fetch_add(size, Ordering::Relaxed);
    PEAK_BYTES.fetch_max(previous.saturating_add(size), Ordering::Relaxed);
}

fn record_dealloc(size: usize) {
    let _ = LIVE_BYTES.try_update(Ordering::Relaxed, Ordering::Relaxed, |live| {
        Some(live.saturating_sub(size))
    });
}

unsafe impl GlobalAlloc for CountingAllocator {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        let pointer = System.alloc(layout);
        if !pointer.is_null() {
            record_alloc(layout.size());
        }
        pointer
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        let pointer = System.alloc_zeroed(layout);
        if !pointer.is_null() {
            record_alloc(layout.size());
        }
        pointer
    }

    unsafe fn dealloc(&self, pointer: *mut u8, layout: Layout) {
        System.dealloc(pointer, layout);
        record_dealloc(layout.size());
    }

    unsafe fn realloc(&self, pointer: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        let new_pointer = System.realloc(pointer, layout, new_size);
        if !new_pointer.is_null() {
            TOTAL_BYTES.fetch_add(new_size, Ordering::Relaxed);
            let _ = LIVE_BYTES.try_update(Ordering::Relaxed, Ordering::Relaxed, |live| {
                Some(live.saturating_sub(layout.size()).saturating_add(new_size))
            });
            PEAK_BYTES.fetch_max(LIVE_BYTES.load(Ordering::Relaxed), Ordering::Relaxed);
        }
        new_pointer
    }
}

#[global_allocator]
static ALLOCATOR: CountingAllocator = CountingAllocator;

#[derive(Clone, Copy)]
struct Limits {
    depth: usize,
    members: usize,
    tokens: usize,
}

/// Per-object key set: a small inline array, then a hashed overflow set. This
/// mirrors the Go key-set shape and keeps ordinary chat objects allocation
/// free until they exceed eight distinct members. The overflow set uses the
/// standard randomized hasher so request-controlled keys do not share one
/// predictable hash sequence; membership never depends on hash order.
struct KeySet {
    inline: [Option<Vec<u8>>; MAX_INLINE_KEYS],
    overflow: Option<HashSet<Vec<u8>>>,
}

impl KeySet {
    fn new() -> Self {
        Self {
            inline: std::array::from_fn(|_| None),
            overflow: None,
        }
    }

    fn contains_or_add(&mut self, key: Vec<u8>) -> bool {
        if let Some(seen) = self.overflow.as_mut() {
            return !seen.insert(key);
        }
        if self
            .inline
            .iter()
            .flatten()
            .any(|existing| existing == &key)
        {
            return true;
        }
        if let Some(slot) = self.inline.iter_mut().find(|slot| slot.is_none()) {
            *slot = Some(key);
            return false;
        }

        let mut seen = HashSet::default();
        for slot in &mut self.inline {
            if let Some(existing) = slot.take() {
                seen.insert(existing);
            }
        }
        let duplicate = !seen.insert(key);
        self.overflow = Some(seen);
        duplicate
    }
}

struct Scanner<'a> {
    raw: &'a [u8],
    pos: usize,
    limits: Limits,
    members: usize,
    tokens: usize,
}

impl<'a> Scanner<'a> {
    fn new(raw: &'a [u8], limits: Limits) -> Self {
        Self {
            raw,
            pos: 0,
            limits,
            members: 0,
            tokens: 0,
        }
    }

    fn check(mut self) -> u32 {
        if let Err(result) = self.value(1) {
            return result;
        }
        // The trailing probe is not a structural token and is not charged to
        // the budget, matching the Go scanner.
        self.skip_space();
        if self.pos < self.raw.len() {
            return RESULT_TRAILING_VALUE;
        }
        RESULT_OK
    }

    fn value(&mut self, depth: usize) -> Result<(), u32> {
        self.begin_token()?;
        self.container(depth)
    }

    fn member_value(&mut self, depth: usize) -> Result<(), u32> {
        self.begin_token()?;
        if self.pos >= self.raw.len() || self.raw[self.pos] != b':' {
            return Err(RESULT_SYNTAX);
        }
        self.pos += 1;
        self.skip_space();
        if self.pos >= self.raw.len() {
            return Err(RESULT_SYNTAX);
        }
        self.container(depth)
    }

    fn begin_token(&mut self) -> Result<(), u32> {
        self.tokens = self.tokens.saturating_add(1);
        if self.tokens > self.limits.tokens {
            return Err(RESULT_TOO_LARGE);
        }
        self.skip_space();
        if self.pos >= self.raw.len() {
            return Err(RESULT_SYNTAX);
        }
        Ok(())
    }

    fn more(&mut self) -> bool {
        self.skip_space();
        self.pos < self.raw.len() && self.raw[self.pos] != b'}' && self.raw[self.pos] != b']'
    }

    fn skip_space(&mut self) {
        while self.pos < self.raw.len() {
            match self.raw[self.pos] {
                b' ' | b'\t' | b'\n' | b'\r' => self.pos += 1,
                _ => return,
            }
        }
    }

    fn container(&mut self, depth: usize) -> Result<(), u32> {
        let byte = self.raw[self.pos];
        match byte {
            b'{' => {
                self.pos += 1;
                if depth > self.limits.depth {
                    return Err(RESULT_TOO_DEEP);
                }
                self.object(depth)
            }
            b'[' => {
                self.pos += 1;
                if depth > self.limits.depth {
                    return Err(RESULT_TOO_DEEP);
                }
                self.array(depth)
            }
            b'"' => self.scan_string().map(|_| ()),
            b't' => self.literal(b"true"),
            b'f' => self.literal(b"false"),
            b'n' => self.literal(b"null"),
            b'-' => self.number(),
            b'0'..=b'9' => self.number(),
            _ => Err(RESULT_SYNTAX),
        }
    }

    fn object(&mut self, depth: usize) -> Result<(), u32> {
        let mut seen = KeySet::new();
        let mut first = true;
        while self.more() {
            self.begin_token()?;
            if !first {
                if self.raw[self.pos] != b',' {
                    return Err(RESULT_SYNTAX);
                }
                self.pos += 1;
                self.skip_space();
                if self.pos >= self.raw.len() {
                    return Err(RESULT_SYNTAX);
                }
            }
            let key = self.key()?;
            self.members = self.members.saturating_add(1);
            if self.members > self.limits.members {
                return Err(RESULT_TOO_LARGE);
            }
            if seen.contains_or_add(key) {
                return Err(RESULT_DUPLICATE_KEY);
            }
            self.member_value(depth + 1)?;
            first = false;
        }
        self.begin_token()?;
        if self.raw[self.pos] != b'}' {
            return Err(RESULT_SYNTAX);
        }
        self.pos += 1;
        Ok(())
    }

    fn array(&mut self, depth: usize) -> Result<(), u32> {
        let mut first = true;
        while self.more() {
            self.begin_token()?;
            if !first {
                if self.raw[self.pos] != b',' {
                    return Err(RESULT_SYNTAX);
                }
                self.pos += 1;
                self.skip_space();
                if self.pos >= self.raw.len() {
                    return Err(RESULT_SYNTAX);
                }
            }
            self.container(depth + 1)?;
            first = false;
        }
        self.begin_token()?;
        if self.raw[self.pos] != b']' {
            return Err(RESULT_SYNTAX);
        }
        self.pos += 1;
        Ok(())
    }

    fn literal(&mut self, want: &[u8]) -> Result<(), u32> {
        if self.raw.len() - self.pos < want.len() {
            return Err(RESULT_SYNTAX);
        }
        for (offset, byte) in want.iter().enumerate() {
            if self.raw[self.pos + offset] != *byte {
                return Err(RESULT_SYNTAX);
            }
        }
        self.pos += want.len();
        Ok(())
    }

    fn number(&mut self) -> Result<(), u32> {
        if self.raw[self.pos] == b'-' {
            self.pos += 1;
            if self.pos >= self.raw.len() {
                return Err(RESULT_SYNTAX);
            }
        }
        match self.raw[self.pos] {
            b'0' => {
                // A leading zero is a complete integer part; following digits
                // belong to a separate token, exactly as the Go scanner treats
                // them.
                self.pos += 1;
            }
            b'1'..=b'9' => {
                self.pos += 1;
                self.skip_digits();
            }
            _ => return Err(RESULT_SYNTAX),
        }
        if self.pos < self.raw.len() && self.raw[self.pos] == b'.' {
            self.pos += 1;
            if self.pos >= self.raw.len() || !is_digit(self.raw[self.pos]) {
                return Err(RESULT_SYNTAX);
            }
            self.skip_digits();
        }
        if self.pos < self.raw.len() && (self.raw[self.pos] == b'e' || self.raw[self.pos] == b'E') {
            self.pos += 1;
            if self.pos < self.raw.len()
                && (self.raw[self.pos] == b'+' || self.raw[self.pos] == b'-')
            {
                self.pos += 1;
            }
            if self.pos >= self.raw.len() || !is_digit(self.raw[self.pos]) {
                return Err(RESULT_SYNTAX);
            }
            self.skip_digits();
        }
        Ok(())
    }

    fn skip_digits(&mut self) {
        while self.pos < self.raw.len() && is_digit(self.raw[self.pos]) {
            self.pos += 1;
        }
    }

    /// Consumes one quoted string and returns its content bounds and whether it
    /// contains a backslash. Values are never decoded; object keys are decoded
    /// later by `key`.
    fn scan_string(&mut self) -> Result<(usize, usize, bool), u32> {
        self.pos += 1;
        let start = self.pos;
        let mut escaped = false;
        while self.pos < self.raw.len() {
            match self.raw[self.pos] {
                b'"' => {
                    let end = self.pos;
                    self.pos += 1;
                    return Ok((start, end, escaped));
                }
                b'\\' => {
                    escaped = true;
                    self.pos += 1;
                    if self.pos >= self.raw.len() {
                        return Err(RESULT_SYNTAX);
                    }
                    match self.raw[self.pos] {
                        b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => self.pos += 1,
                        b'u' => {
                            if self.pos + 4 >= self.raw.len() {
                                return Err(RESULT_SYNTAX);
                            }
                            for offset in 1..=4 {
                                if !is_hex(self.raw[self.pos + offset]) {
                                    return Err(RESULT_SYNTAX);
                                }
                            }
                            self.pos += 5;
                        }
                        _ => return Err(RESULT_SYNTAX),
                    }
                }
                byte if byte < 0x20 => return Err(RESULT_SYNTAX),
                _ => self.pos += 1,
            }
        }
        Err(RESULT_SYNTAX)
    }

    /// Consumes one object key and returns its decoded bytes. The identity
    /// rules match Go's `encoding/json` on Go 1.25: invalid UTF-8 bytes and
    /// unpaired UTF-16 surrogates both decode to U+FFFD before comparison.
    fn key(&mut self) -> Result<Vec<u8>, u32> {
        if self.pos >= self.raw.len() || self.raw[self.pos] != b'"' {
            return Err(RESULT_SYNTAX);
        }
        let (start, end, escaped) = self.scan_string()?;
        let content = &self.raw[start..end];
        if !escaped && std::str::from_utf8(content).is_ok() {
            return Ok(content.to_vec());
        }
        Ok(decode_string(content))
    }
}

fn is_digit(byte: u8) -> bool {
    byte.is_ascii_digit()
}

fn is_hex(byte: u8) -> bool {
    byte.is_ascii_hexdigit()
}

fn utf8_sequence_length(first: u8) -> usize {
    match first {
        0xc2..=0xdf => 2,
        0xe0..=0xef => 3,
        0xf0..=0xf4 => 4,
        _ => 1,
    }
}

fn decode_hex4(bytes: &[u8]) -> u32 {
    let mut value = 0_u32;
    for byte in &bytes[..4] {
        let digit = match byte {
            b'0'..=b'9' => u32::from(byte - b'0'),
            b'a'..=b'f' => u32::from(byte - b'a' + 10),
            _ => u32::from(byte - b'A' + 10),
        };
        value = (value << 4) | digit;
    }
    value
}

fn push_char(dst: &mut Vec<u8>, value: u32) {
    if let Some(character) = char::from_u32(value) {
        let mut encoded = [0_u8; 4];
        dst.extend_from_slice(character.encode_utf8(&mut encoded).as_bytes());
    } else {
        dst.extend_from_slice("\u{FFFD}".as_bytes());
    }
}

fn decode_string(source: &[u8]) -> Vec<u8> {
    let mut decoded = Vec::with_capacity(source.len());
    let mut index = 0;
    while index < source.len() {
        let byte = source[index];
        match byte {
            b'\\' => {
                index += 1;
                if index >= source.len() {
                    decoded.extend_from_slice("\u{FFFD}".as_bytes());
                    break;
                }
                match source[index] {
                    b'"' | b'\\' | b'/' => {
                        decoded.push(source[index]);
                        index += 1;
                    }
                    b'b' => {
                        decoded.push(0x08);
                        index += 1;
                    }
                    b'f' => {
                        decoded.push(0x0c);
                        index += 1;
                    }
                    b'n' => {
                        decoded.push(b'\n');
                        index += 1;
                    }
                    b'r' => {
                        decoded.push(b'\r');
                        index += 1;
                    }
                    b't' => {
                        decoded.push(b'\t');
                        index += 1;
                    }
                    b'u' => {
                        if index + 5 > source.len() {
                            decoded.extend_from_slice("\u{FFFD}".as_bytes());
                            break;
                        }
                        let value = decode_hex4(&source[index + 1..index + 5]);
                        index += 5;
                        if (0xd800..=0xdfff).contains(&value) {
                            let mut paired = false;
                            if index + 6 <= source.len()
                                && source[index] == b'\\'
                                && source[index + 1] == b'u'
                            {
                                let low = decode_hex4(&source[index + 2..index + 6]);
                                if (0xd800..=0xdbff).contains(&value)
                                    && (0xdc00..=0xdfff).contains(&low)
                                {
                                    let combined =
                                        0x1_0000 + ((value - 0xd800) << 10) + (low - 0xdc00);
                                    push_char(&mut decoded, combined);
                                    index += 6;
                                    paired = true;
                                }
                            }
                            if !paired {
                                decoded.extend_from_slice("\u{FFFD}".as_bytes());
                            }
                        } else {
                            push_char(&mut decoded, value);
                        }
                    }
                    _ => {
                        decoded.extend_from_slice("\u{FFFD}".as_bytes());
                        index += 1;
                    }
                }
            }
            byte if byte < 0x80 => {
                decoded.push(byte);
                index += 1;
            }
            _ => {
                // Copy one complete UTF-8 sequence at a time. Decoding the
                // whole remainder would swallow later backslash escapes.
                let length = utf8_sequence_length(byte);
                let end = index.saturating_add(length);
                if end <= source.len() && std::str::from_utf8(&source[index..end]).is_ok() {
                    decoded.extend_from_slice(&source[index..end]);
                    index = end;
                } else {
                    decoded.extend_from_slice("\u{FFFD}".as_bytes());
                    index += 1;
                }
            }
        }
    }
    decoded
}

/// C ABI: validate one JSON value and return a fixed result code.
///
/// # Safety
///
/// `raw` must point to at least `len` readable bytes, or be null when `len` is
/// zero. The scan does not retain the pointer.
#[no_mangle]
pub unsafe extern "C" fn sluice_jsonstrict_check(
    raw: *const u8,
    len: usize,
    max_depth: usize,
    max_members: usize,
    max_tokens: usize,
) -> u32 {
    let limits = Limits {
        depth: max_depth.min(MAX_DEPTH),
        members: max_members,
        tokens: max_tokens,
    };
    if len == 0 {
        return Scanner::new(&[], limits).check();
    }
    if raw.is_null() {
        return RESULT_SYNTAX;
    }
    let bytes = std::slice::from_raw_parts(raw, len);
    Scanner::new(bytes, limits).check()
}

#[no_mangle]
pub extern "C" fn sluice_jsonstrict_abi_version() -> u32 {
    ABI_VERSION
}

/// Fixed call-overhead probe: the empty body isolates the Go-to-C transition.
#[no_mangle]
pub extern "C" fn sluice_jsonstrict_noop() {}

#[no_mangle]
pub extern "C" fn sluice_jsonstrict_alloc_reset() {
    BASELINE_BYTES.store(LIVE_BYTES.load(Ordering::Relaxed), Ordering::Relaxed);
    PEAK_BYTES.store(0, Ordering::Relaxed);
    TOTAL_BYTES.store(0, Ordering::Relaxed);
}

#[no_mangle]
pub extern "C" fn sluice_jsonstrict_alloc_total() -> usize {
    TOTAL_BYTES.load(Ordering::Relaxed)
}

#[no_mangle]
pub extern "C" fn sluice_jsonstrict_alloc_peak() -> usize {
    PEAK_BYTES
        .load(Ordering::Relaxed)
        .saturating_sub(BASELINE_BYTES.load(Ordering::Relaxed))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn scan(raw: &[u8], limits: Limits) -> u32 {
        Scanner::new(raw, limits).check()
    }

    fn default_limits() -> Limits {
        Limits {
            depth: 64,
            members: 2 * 1024 * 1024,
            tokens: 8 * 1024 * 1024,
        }
    }

    #[test]
    fn accepts_valid_documents() {
        for raw in [
            &br#"{}"#[..],
            br#"[]"#,
            br#"{"a":{"b":{"c":1}}}"#,
            br#"[{"a":1},{"a":2}]"#,
            br#"{"a\u0062c":1,"\u0061":2}"#,
            br#"[1,true,false,null,"s",1.25,-2e3]"#,
            br#"{"big":123456789012345678901234567890,"neg":-1}"#,
            b"  {\n\t\"a\" : [ 1, 2 ] }  ",
            br#"{"text":"{not an object} [nor array]"}"#,
        ] {
            assert_eq!(scan(raw, default_limits()), RESULT_OK, "{raw:?}");
        }
    }

    #[test]
    fn rejects_duplicates_at_every_depth() {
        for raw in [
            &br#"{"a":1,"a":2}"#[..],
            br#"{"messages":[{"role":"user","role":"assistant"}]}"#,
            br#"{"\u0061":1,"a":2}"#,
            br#"[{"a":1,"a":2},{"b":3}]"#,
            br#"{"\ud800":1,"\ud801":2}"#,
            b"{\"\xff\":1,\"\\ufffd\":2}",
            br#"{"k0":0,"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9,"k0":10}"#,
        ] {
            assert_eq!(scan(raw, default_limits()), RESULT_DUPLICATE_KEY, "{raw:?}");
        }
    }

    #[test]
    fn rejects_malformed_and_trailing_data() {
        for raw in [
            &b""[..],
            b"   ",
            br#"{"a":1"#,
            br#"[1,2"#,
            br#"{"a":"b}"#,
            br#"{"a":1}{"b":2}"#,
            br#"{"a":1} x"#,
            br#"{"a":1} 2"#,
            br#"{'a':1}"#,
            br#"{"a":1,}"#,
            br#"{a:1}"#,
            br#"[]{}"#,
            br#"{"a":1 "b":2}"#,
            b"[1,]",
            b"[1 2]",
            b"[1:2]",
            b"\xff",
        ] {
            let result = scan(raw, default_limits());
            assert_ne!(result, RESULT_OK, "{raw:?}");
            assert_ne!(result, RESULT_DUPLICATE_KEY, "{raw:?}");
        }
    }

    #[test]
    fn honors_depth_member_and_token_budgets() {
        let depth_at_limit = format!("{}1{}", r#"{"x":"#.repeat(64), "}".repeat(64));
        assert_eq!(scan(depth_at_limit.as_bytes(), default_limits()), RESULT_OK);
        let depth_over = format!("{}1{}", r#"{"x":"#.repeat(65), "}".repeat(65));
        assert_eq!(
            scan(depth_over.as_bytes(), default_limits()),
            RESULT_TOO_DEEP
        );
        assert_eq!(
            scan(
                br#"{"a":1,"b":2}"#,
                Limits {
                    depth: 8,
                    members: 1,
                    tokens: 64
                }
            ),
            RESULT_TOO_LARGE
        );
        assert_eq!(
            scan(
                br#"{"a":1}"#,
                Limits {
                    depth: 8,
                    members: 8,
                    tokens: 4
                }
            ),
            RESULT_OK
        );
        assert_eq!(
            scan(
                br#"{"a":1}"#,
                Limits {
                    depth: 8,
                    members: 8,
                    tokens: 3
                }
            ),
            RESULT_TOO_LARGE
        );
    }

    #[test]
    fn key_decoding_matches_json_replacement_rules() {
        for raw in [
            &br#"{"\ud800":1,"\ufffd":2}"#[..],
            br#"{"\ud800\ud800":1,"\udbff\udbff":2}"#,
            r#"{"\ud83d\ude80":1,"🚀":2}"#.as_bytes(),
        ] {
            assert_eq!(scan(raw, default_limits()), RESULT_DUPLICATE_KEY, "{raw:?}");
        }
        assert_eq!(
            scan(br#"{"\ud800\udc00":1,"\ud800":2}"#, default_limits()),
            RESULT_OK
        );
    }

    #[test]
    fn abi_clamps_caller_depth_to_hard_max() {
        let at_max = format!("{}1{}", r#"{"x":"#.repeat(MAX_DEPTH), "}".repeat(MAX_DEPTH));
        let over_max = format!(
            "{}1{}",
            r#"{"x":"#.repeat(MAX_DEPTH + 1),
            "}".repeat(MAX_DEPTH + 1)
        );
        let smaller = format!("{}1{}", r#"{"x":"#.repeat(2), "}".repeat(2));
        unsafe {
            assert_eq!(
                sluice_jsonstrict_check(
                    at_max.as_ptr(),
                    at_max.len(),
                    usize::MAX,
                    usize::MAX,
                    usize::MAX
                ),
                RESULT_OK
            );
            assert_eq!(
                sluice_jsonstrict_check(
                    over_max.as_ptr(),
                    over_max.len(),
                    usize::MAX,
                    usize::MAX,
                    usize::MAX
                ),
                RESULT_TOO_DEEP
            );
            assert_eq!(
                sluice_jsonstrict_check(smaller.as_ptr(), smaller.len(), 1, usize::MAX, usize::MAX),
                RESULT_TOO_DEEP
            );
        }
    }

    #[test]
    fn abi_version_is_fixed() {
        assert_eq!(sluice_jsonstrict_abi_version(), 1);
    }
}
