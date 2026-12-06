// SPDX-License-Identifier: Apache-2.0
//! Allocation, parse-count and URL-passthrough regressions for inline media.
//!
//! The allocator wrapper lives in this integration-test binary only, so the
//! measurement cannot be polluted by other test binaries. A single test runs
//! all phases sequentially because a second test thread would share the peak.

use std::alloc::{GlobalAlloc, Layout, System};
use std::sync::atomic::{AtomicUsize, Ordering};

use serde_json::Value;
use sluice_protocol::cross_request::{decode_request, encode_request};
use sluice_protocol::snapshot::{parse_count, reset_parse_count, BodyOverrides, RequestSnapshot};
use sluice_protocol::Protocol;

static CURRENT: AtomicUsize = AtomicUsize::new(0);
static PEAK: AtomicUsize = AtomicUsize::new(0);

struct CountingAllocator;

unsafe impl GlobalAlloc for CountingAllocator {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        let pointer = unsafe { System.alloc(layout) };
        if !pointer.is_null() {
            add(layout.size());
        }
        pointer
    }

    unsafe fn dealloc(&self, pointer: *mut u8, layout: Layout) {
        unsafe { System.dealloc(pointer, layout) };
        CURRENT.fetch_sub(layout.size(), Ordering::Relaxed);
    }

    unsafe fn realloc(&self, pointer: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        let new_pointer = unsafe { System.realloc(pointer, layout, new_size) };
        if !new_pointer.is_null() {
            if new_size >= layout.size() {
                add(new_size - layout.size());
            } else {
                CURRENT.fetch_sub(layout.size() - new_size, Ordering::Relaxed);
            }
        }
        new_pointer
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        let pointer = unsafe { System.alloc_zeroed(layout) };
        if !pointer.is_null() {
            add(layout.size());
        }
        pointer
    }
}

#[global_allocator]
static ALLOCATOR: CountingAllocator = CountingAllocator;

fn add(size: usize) {
    let now = CURRENT.fetch_add(size, Ordering::Relaxed) + size;
    PEAK.fetch_max(now, Ordering::Relaxed);
}

fn start_peak() -> usize {
    let current = CURRENT.load(Ordering::Relaxed);
    PEAK.store(current, Ordering::Relaxed);
    current
}

#[test]
fn large_inline_media_has_one_parse_bounded_peak_and_url_passthrough() {
    const RAW_BYTES: usize = 7_500_000; // Exactly 10,000,000 base64 bytes.
    let mut raw = vec![0u8; RAW_BYTES];
    raw[..8].copy_from_slice(&[0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a]);
    let payload = base64_encode(&raw);
    assert_eq!(payload.len(), 10_000_000);

    let mut body = String::with_capacity(payload.len() + 256);
    body.push_str(
        r#"{"model":"build","stream":false,"max_tokens":128,"messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"data:image/png;base64,"#,
    );
    body.push_str(&payload);
    body.push_str(r#""}}]}]}"#);

    reset_parse_count();
    let baseline = start_peak();
    let (snapshot, _, stream) =
        RequestSnapshot::parse(body.as_bytes(), Protocol::OpenAiChat).expect("large body parses");
    let ir = decode_request(Protocol::OpenAiChat, &snapshot, stream).expect("image decodes");
    let encoded = encode_request(
        Protocol::OpenAiResponses,
        &ir,
        "wire-large",
        &BodyOverrides::default(),
    )
    .expect("Responses encodes the image");
    let peak = PEAK.load(Ordering::Relaxed);

    assert_eq!(
        parse_count(),
        1,
        "one client body must be parsed exactly once"
    );
    let output = String::from_utf8(encoded).expect("encoded JSON is UTF-8");
    assert!(
        output.contains(&payload),
        "the inline payload must survive byte for byte"
    );
    let value: Value = serde_json::from_str(&output).expect("encoded JSON");
    let image_url = value["input"][0]["content"][1]["image_url"]
        .as_str()
        .expect("input_image image_url");
    assert_eq!(image_url, format!("data:image/png;base64,{payload}"));

    let peak_delta = peak.saturating_sub(baseline);
    eprintln!(
        "large inline image: body={} bytes peak_delta={} bytes",
        body.len(),
        peak_delta
    );
    assert!(
        peak_delta <= body.len() * 5,
        "peak allocation {} must stay within five copies of the {} byte body",
        peak_delta,
        body.len()
    );

    // A remote source stays a URL on every native target. The sentinel host is
    // loopback and is never contacted: these codecs have no network path.
    let sentinel = "https://127.0.0.1:9/synthetic.png?sig=local-only";
    let url_body = serde_json::json!({
        "model": "build",
        "stream": false,
        "max_tokens": 128,
        "messages": [{
            "role": "user",
            "content": [
                {"type": "text", "text": "describe"},
                {"type": "image_url", "image_url": {"url": sentinel}}
            ]
        }]
    });
    let bytes = serde_json::to_vec(&url_body).expect("URL body serializes");
    reset_parse_count();
    let (snapshot, _, stream) =
        RequestSnapshot::parse(&bytes, Protocol::OpenAiChat).expect("URL body parses");
    let ir = decode_request(Protocol::OpenAiChat, &snapshot, stream).expect("URL image decodes");
    for target in [
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
    ] {
        let encoded = encode_request(target, &ir, "wire-large", &BodyOverrides::default())
            .expect("URL image encodes");
        let output = String::from_utf8(encoded).expect("encoded JSON is UTF-8");
        assert!(
            output.contains(sentinel),
            "{target:?} must keep the original URL"
        );
        assert!(!output.contains("base64,"), "{target:?} must not inline it");
    }
    assert_eq!(parse_count(), 1, "the URL body is parsed once");
}

/// Standard padded base64 for the test payload.
fn base64_encode(data: &[u8]) -> String {
    const ALPHABET: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::with_capacity(data.len().div_ceil(3) * 4);
    for chunk in data.chunks(3) {
        let a = chunk[0] as u32;
        let b = chunk.get(1).copied().unwrap_or(0) as u32;
        let c = chunk.get(2).copied().unwrap_or(0) as u32;
        out.push(ALPHABET[(a >> 2) as usize] as char);
        out.push(ALPHABET[(((a & 0x03) << 4) | (b >> 4)) as usize] as char);
        out.push(if chunk.len() > 1 {
            ALPHABET[(((b & 0x0f) << 2) | (c >> 6)) as usize] as char
        } else {
            '='
        });
        out.push(if chunk.len() > 2 {
            ALPHABET[(c & 0x3f) as usize] as char
        } else {
            '='
        });
    }
    out
}
