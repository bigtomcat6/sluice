// SPDX-License-Identifier: Apache-2.0
//! Allocation, parse-count and URL-passthrough regressions for inline media.
//!
//! The allocator wrapper lives in this integration-test binary only, so the
//! measurement cannot be polluted by other test binaries. A single test runs
//! all phases sequentially because a second test thread would share the peak.

use std::alloc::{GlobalAlloc, Layout, System};
use std::sync::atomic::{AtomicUsize, Ordering};

use serde_json::Value;
use sluice_protocol::cross_request::{decode_request, encode_request, passthrough_responses};
use sluice_protocol::snapshot::{parse_count, reset_parse_count, BodyOverrides, RequestSnapshot};
use sluice_protocol::Protocol;

static CURRENT: AtomicUsize = AtomicUsize::new(0);
static PEAK: AtomicUsize = AtomicUsize::new(0);
static LARGE_ALLOCATED: AtomicUsize = AtomicUsize::new(0);

/// Every individual allocation at or above this size is counted towards the
/// cumulative total. This catches a transient full-payload copy that a peak
/// sample taken only after allocation could miss.
const LARGE_ALLOCATION: usize = 1024 * 1024;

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
    if size >= LARGE_ALLOCATION {
        LARGE_ALLOCATED.fetch_add(size, Ordering::Relaxed);
    }
    let now = CURRENT.fetch_add(size, Ordering::Relaxed) + size;
    PEAK.fetch_max(now, Ordering::Relaxed);
}

fn start_peak() -> usize {
    let current = CURRENT.load(Ordering::Relaxed);
    PEAK.store(current, Ordering::Relaxed);
    LARGE_ALLOCATED.store(0, Ordering::Relaxed);
    current
}

fn large_allocated() -> usize {
    LARGE_ALLOCATED.load(Ordering::Relaxed)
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
    let large = large_allocated();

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
        "large inline image: body={} bytes peak_delta={} bytes large={} bytes",
        body.len(),
        peak_delta,
        large
    );
    assert!(
        peak_delta <= body.len() * 4,
        "peak allocation {} must stay within four copies of the {} byte body",
        peak_delta,
        body.len()
    );
    assert!(
        large <= body.len() * 4 + 4096,
        "cumulative large allocations {} must stay within four copies of the {} byte body",
        large,
        body.len()
    );

    // The real public tool-image path: a Chat tool result carrying an inline
    // image is moved after the complete tool-result run by the shared decode.
    let mut tool_body = String::with_capacity(payload.len() + 512);
    tool_body.push_str(
        r#"{"model":"build","stream":false,"max_tokens":128,"messages":[{"role":"user","content":"use the tool"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_img","type":"function","function":{"name":"read_image","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_img","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,"#,
    );
    tool_body.push_str(&payload);
    tool_body.push_str(r#""}}]},{"role":"user","content":"describe"}]}"#);

    reset_parse_count();
    let baseline = start_peak();
    let (snapshot, _, stream) = RequestSnapshot::parse(tool_body.as_bytes(), Protocol::OpenAiChat)
        .expect("large tool body parses");
    let ir = decode_request(Protocol::OpenAiChat, &snapshot, stream).expect("tool image decodes");
    let encoded = encode_request(
        Protocol::OpenAiChat,
        &ir,
        "wire-large",
        &BodyOverrides::default(),
    )
    .expect("Chat encodes the relocated tool image");
    let peak = PEAK.load(Ordering::Relaxed);
    let large = large_allocated();
    assert_eq!(
        parse_count(),
        1,
        "the tool-image body must be parsed exactly once"
    );
    let output = String::from_utf8(encoded).expect("encoded JSON is UTF-8");
    assert!(
        output.contains(&payload),
        "the tool image payload must survive byte for byte"
    );
    let value: Value = serde_json::from_str(&output).expect("encoded JSON");
    let messages = value["messages"].as_array().expect("messages array");
    assert_eq!(messages.len(), 5, "tool image moves after the tool run");
    assert_eq!(
        messages[2]["content"][0]["text"],
        "Images from this tool result follow."
    );
    assert_eq!(messages[3]["role"], "user");
    assert_eq!(messages[3]["content"][0]["type"], "image_url");
    assert_eq!(messages[4]["content"], "describe");
    let tool_peak = peak.saturating_sub(baseline);
    eprintln!(
        "large tool image: body={} bytes peak_delta={} bytes large={} bytes",
        tool_body.len(),
        tool_peak,
        large
    );
    assert!(
        tool_peak <= tool_body.len() * 4,
        "tool-image peak allocation {} exceeds four copies of {}",
        tool_peak,
        tool_body.len()
    );
    assert!(
        large <= tool_body.len() * 4,
        "tool-image cumulative large allocations {} exceed four copies of {}",
        large,
        tool_body.len()
    );

    // Native Responses must not clone inline media during admission or
    // reparse the unchanged input when an overlay changes another field.
    raw[..8].copy_from_slice(b"%PDF-1.4");
    let pdf = base64_encode(&raw);
    for (kind, field, mime, payload) in [
        ("input_image", "image_url", "image/png", &payload),
        ("input_file", "file_data", "application/pdf", &pdf),
    ] {
        let mut responses_body = format!(
            r#"{{"model":"build","stream":false,"max_output_tokens":128,"input":[{{"type":"message","role":"user","content":[{{"type":"{kind}","{field}":"data:{mime};base64,"#,
        );
        responses_body.push_str(payload);
        responses_body.push_str(r#""}]}]}"#);
        let mut overrides = BodyOverrides::default();
        overrides.insert("store", "true".into());
        for (overlay, store) in [(&BodyOverrides::default(), false), (&overrides, true)] {
            reset_parse_count();
            let baseline = start_peak();
            let (snapshot, _, _) =
                RequestSnapshot::parse(responses_body.as_bytes(), Protocol::OpenAiResponses)
                    .expect("large Responses body parses");
            let encoded = passthrough_responses(&snapshot, "wire-large", overlay)
                .expect("native Responses media passes through");
            let responses_peak = PEAK.load(Ordering::Relaxed).saturating_sub(baseline);
            let large = large_allocated();
            assert_eq!(parse_count(), 1, "native Responses has one body parse");
            let output = String::from_utf8(encoded).expect("encoded JSON is UTF-8");
            assert!(output.contains(snapshot.raw_field("input").unwrap()));
            assert!(output.contains(if store {
                r#""store":true"#
            } else {
                r#""store":false"#
            }));
            eprintln!(
                "large native Responses {kind} (store={store}): body={} bytes peak_delta={responses_peak} bytes large={large} bytes",
                responses_body.len(),
            );
            assert!(responses_peak <= responses_body.len() * 2 + 4096);
            assert!(
                large <= responses_body.len() * 2 + 4096,
                "{kind} cumulative large allocations {large} exceed two copies of {}",
                responses_body.len()
            );
        }
    }

    // A remote source stays a URL on every native target. The sentinel host is
    // loopback and is never contacted: these codecs have no network path.
    let sentinel = "HTTPS://127.0.0.1:9/synthetic%2Epng?sig=user@local.test%zz";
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
