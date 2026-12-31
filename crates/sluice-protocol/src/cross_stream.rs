// SPDX-License-Identifier: Apache-2.0
//! Cross-protocol translation of streaming responses.
//!
//! The runtime owns byte decoding, SSE/NDJSON framing, one JSON parse per
//! frame, upstream error classification, usage observation, header policy and
//! cancellation. This module owns only the load-bearing event conversion:
//!
//! ```text
//! ParsedFrame -> source decoder -> Event IR -> target encoder -> SSE frames
//! ```
//!
//! The translator is deliberately incremental. Text, thinking and tool
//! arguments are forwarded as they arrive. A target that cannot represent
//! interleaving (Anthropic Messages) keeps source blocks in strict FIFO start
//! order: the first block streams immediately, while later blocks wait whole
//! until every predecessor has genuinely ended. A later tool block never
//! reopens or reuses an ID.
//!
//! Retained waiting payload is bounded twice: a per-stream counter for waiting
//! tool arguments and a shared in-flight byte budget for all waiting payload.
//! Reservations are nonblocking and remain attached to emitted frame bytes
//! until their last downstream owner drops them. Promotion drains in bounded
//! steps, so a slow client cannot make the encoder materialize a whole
//! deferred block or free its budget before delivery.
//!
//! Completion is genuine: a target terminal is emitted only after the source's
//! own terminal (`[DONE]`, `message_stop`, `response.completed`/`incomplete`).
//! EOF, upstream failures and truncation are runtime decisions; this module
//! never invents a success terminal for them.

use std::collections::{BTreeMap, BTreeSet, LinkedList, VecDeque};
use std::io::Write as _;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use bytes::Bytes;
use serde::Serialize;
use serde_json::{json, Map, Value};

use crate::adapter::{AdapterError, AdapterSchema};
use crate::ndjson::MAX_NDJSON_LINE_BYTES;
use crate::protocol::Protocol;
use crate::response_events::{InputTransformation, ResponsePhase, OUTPUT_IMAGE_NOTICE};
use crate::sse::{encode_event, MAX_SSE_LINE_BYTES};
use crate::tool_names::ToolNameMap;

#[path = "chat_response_events.rs"]
pub mod chat_response_events;

fn json_event(kind: Option<&str>, fields: &impl Serialize) -> Vec<u8> {
    // Count the encoded payload before allocating. Terminal frames embed the
    // whole retained reply, so growing a fresh vector through a geometric
    // doubling sequence would re-request and copy the payload several times.
    let mut counted = CountWriter(0);
    serde_json::to_writer(&mut counted, fields).expect("JSON fields serialize to a byte vector");
    let capacity = kind.map_or(0, |kind| 7 + kind.len() + 1) + 6 + counted.0 + 2;
    let mut out = Vec::with_capacity(capacity);
    if let Some(kind) = kind {
        out.extend_from_slice(b"event: ");
        out.extend_from_slice(kind.as_bytes());
        out.push(b'\n');
    }
    out.extend_from_slice(b"data: ");
    serde_json::to_writer(&mut out, fields).expect("JSON fields serialize to a byte vector");
    out.extend_from_slice(b"\n\n");
    out
}

/// A serializer sink that only measures, so a frame can allocate its exact
/// serialized size once.
struct CountWriter(usize);

impl std::io::Write for CountWriter {
    fn write(&mut self, buffer: &[u8]) -> std::io::Result<usize> {
        self.0 += buffer.len();
        Ok(buffer.len())
    }

    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

/// Exact serialized length of a JSON string, matching the escape table used by
/// the parser's JSON writer. It lets a hot frame reserve once instead of
/// growing through the serializer and reallocating.
fn json_string_len(value: &str) -> usize {
    let mut len = 2;
    for byte in value.bytes() {
        len += match byte {
            b'"' | b'\\' | b'\x08' | b'\x09' | b'\x0a' | b'\x0c' | b'\x0d' => 2,
            0x00..=0x1f => 6,
            _ => 1,
        };
    }
    len
}

fn write_json_string(out: &mut Vec<u8>, value: &str) {
    serde_json::to_writer(out, value).expect("a JSON string always serializes to a byte vector");
}

fn decimal_len_i64(value: i64) -> usize {
    let mut magnitude = value.unsigned_abs();
    let mut len = 1;
    while magnitude >= 10 {
        magnitude /= 10;
        len += 1;
    }
    if value < 0 {
        len + 1
    } else {
        len
    }
}

fn decimal_len_u64(value: u64) -> usize {
    let mut magnitude = value;
    let mut len = 1;
    while magnitude >= 10 {
        magnitude /= 10;
        len += 1;
    }
    len
}

fn write_decimal(out: &mut Vec<u8>, value: u64) {
    write!(out, "{value}").expect("writing to a byte vector cannot fail");
}

fn write_decimal_i64(out: &mut Vec<u8>, value: i64) {
    write!(out, "{value}").expect("writing to a byte vector cannot fail");
}

/// Default bound for decoded tool-argument bytes retained per stream while a
/// Messages target waits for an earlier block to end.
pub const DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES: usize = 2 * 1024 * 1024;

/// Default process-wide bound for all waiting interleaving payload retained by
/// translators that share one [`InFlightByteBudget`].
pub const MAX_IN_FLIGHT_WAITING_BYTES: usize = 64 * 1024 * 1024;

/// A nonblocking reservation pool shared by every stream translating through
/// the same runtime. Reservations are atomic; a failed reservation never
/// partially retains payload.
#[derive(Debug)]
pub struct InFlightByteBudget {
    limit: usize,
    used: AtomicUsize,
}

impl InFlightByteBudget {
    pub const fn new(limit: usize) -> Self {
        Self {
            limit,
            used: AtomicUsize::new(0),
        }
    }

    pub fn limit(&self) -> usize {
        self.limit
    }

    /// Bytes currently reserved by translators and their downstream frames.
    pub fn used(&self) -> usize {
        self.used.load(Ordering::Acquire)
    }

    fn try_reserve(&self, bytes: usize) -> bool {
        if bytes == 0 {
            return true;
        }
        let mut current = self.used.load(Ordering::Relaxed);
        loop {
            let Some(next) = current.checked_add(bytes) else {
                return false;
            };
            if next > self.limit {
                return false;
            }
            match self.used.compare_exchange_weak(
                current,
                next,
                Ordering::AcqRel,
                Ordering::Relaxed,
            ) {
                Ok(_) => return true,
                Err(actual) => current = actual,
            }
        }
    }

    fn release(&self, bytes: usize) {
        if bytes == 0 {
            return;
        }
        let prior = self.used.fetch_sub(bytes, Ordering::AcqRel);
        debug_assert!(prior >= bytes, "in-flight byte budget underflow");
    }
}

/// A reservation transferred from encoder state into the emitted frame.
#[derive(Debug)]
struct BudgetLease {
    budget: Arc<InFlightByteBudget>,
    bytes: usize,
}

impl Drop for BudgetLease {
    fn drop(&mut self) {
        self.budget.release(self.bytes);
    }
}

struct LeasedFrame {
    bytes: Vec<u8>,
    _lease: BudgetLease,
}

impl AsRef<[u8]> for LeasedFrame {
    fn as_ref(&self) -> &[u8] {
        &self.bytes
    }
}

/// Upper bound for the encoder state retained only to finish an item (text
/// accumulated for a done event, tool arguments repeated in a Responses
/// terminal, and so on). This is intentionally smaller than a response body
/// cap: it is state that survives across frames, not a copy of the stream.
const MAX_RETAINED_BYTES: usize = 16 * 1024 * 1024;

/// The Responses decoder validates every item until its terminal snapshot, so
/// its retained state is bounded more tightly than a target encoder's.
const MAX_RESPONSES_DECODER_BYTES: usize = 1024 * 1024;

/// A whole stream holds at most this many item identities. This bounds maps,
/// vectors and empty items even when their byte charges stay small.
const MAX_RETAINED_ITEMS: usize = 1024;

/// One Responses item may skip at most this many content-part positions before
/// the stream is rejected. The decoder byte budget remains the overall bound.
const MAX_SKIPPED_CONTENT_PARTS: usize = 1024;

/// Per-item bookkeeping (map nodes, vector slots, flags) charged before an
/// identity, text, reasoning or argument byte is retained.
const RETAINED_ITEM_OVERHEAD: usize = 128;

/// A Messages target holds at most this many source blocks. The byte budgets
/// alone cannot bound a stream of empty or tiny interleaved blocks.
const MAX_INTERLEAVE_BLOCKS: usize = 1024;

/// Waiting blocks retain each source delta boundary rather than coalescing it,
/// so the fragment count itself needs a bound.
const MAX_INTERLEAVE_SEGMENTS: usize = 64 * 1024;

/// Per-block and per-fragment bookkeeping charged to the shared in-flight
/// budget before the corresponding node is retained.
const INTERLEAVE_BLOCK_OVERHEAD: usize = 128;
const INTERLEAVE_FRAGMENT_OVERHEAD: usize = 16;

#[derive(Clone, Copy, Debug)]
struct Retained {
    bytes: usize,
    items: usize,
    limit: usize,
}

impl Default for Retained {
    fn default() -> Self {
        Self::with_limit(MAX_RETAINED_BYTES)
    }
}

impl Retained {
    fn with_limit(limit: usize) -> Self {
        Self {
            bytes: 0,
            items: 0,
            limit,
        }
    }

    fn reserve(&mut self, bytes: usize) -> Result<(), AdapterError> {
        if bytes > self.limit.saturating_sub(self.bytes) {
            return Err(AdapterError::new("stream retained too much state"));
        }
        self.bytes += bytes;
        Ok(())
    }

    fn reserve_item(&mut self, id: &str) -> Result<(), AdapterError> {
        if self.items >= MAX_RETAINED_ITEMS {
            return Err(AdapterError::new("stream retains too many items"));
        }
        self.reserve(RETAINED_ITEM_OVERHEAD.saturating_add(id.len()))?;
        self.items += 1;
        Ok(())
    }
}

/// Exact bytes accumulated across a stream, stored in fixed-size pages instead
/// of one geometrically growing string. Appending never copies or reallocates
/// an earlier page, so a retained prefix cannot double in a single delta. A
/// page boundary may split a UTF-8 sequence; only byte-for-byte comparison and
/// the final join interpret the payload, so that is safe.
const RETAINED_TEXT_PAGE_BYTES: usize = 96;

struct RetainedTextPage {
    len: u8,
    bytes: [u8; RETAINED_TEXT_PAGE_BYTES],
}

/// Unit-test-only ledger of allocations made by [`RetainedText::push_str`].
///
/// The production function has no counters. Unit tests enable the shared
/// allocator scope, then read this window before and after one source event;
/// the delta is exactly the requested bytes of the retained append, without
/// the emitted frames, map startup, or the one-time close flatten.
#[cfg(test)]
mod retained_alloc_probe {
    use std::cell::Cell;

    use crate::test_alloc::{snapshot, AllocStats};

    #[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
    pub(super) struct AppendStats {
        pub(super) bytes: u64,
        pub(super) allocations: u64,
        pub(super) appends: u64,
        pub(super) appended_bytes: u64,
    }

    impl std::ops::Sub for AppendStats {
        type Output = Self;

        fn sub(self, other: Self) -> Self {
            Self {
                bytes: self.bytes.saturating_sub(other.bytes),
                allocations: self.allocations.saturating_sub(other.allocations),
                appends: self.appends.saturating_sub(other.appends),
                appended_bytes: self.appended_bytes.saturating_sub(other.appended_bytes),
            }
        }
    }

    thread_local! {
        static BYTES: Cell<u64> = const { Cell::new(0) };
        static ALLOCATIONS: Cell<u64> = const { Cell::new(0) };
        static APPENDS: Cell<u64> = const { Cell::new(0) };
        static APPENDED_BYTES: Cell<u64> = const { Cell::new(0) };
    }

    pub(super) fn begin() -> AllocStats {
        snapshot()
    }

    pub(super) fn record(before: AllocStats, appended: usize) {
        let after = snapshot();
        BYTES.with(|cell| {
            cell.set(
                cell.get()
                    .saturating_add(after.bytes.saturating_sub(before.bytes)),
            )
        });
        ALLOCATIONS.with(|cell| {
            cell.set(
                cell.get()
                    .saturating_add(after.count.saturating_sub(before.count)),
            )
        });
        APPENDS.with(|cell| cell.set(cell.get().saturating_add(1)));
        APPENDED_BYTES.with(|cell| {
            cell.set(cell.get().saturating_add(appended as u64));
        });
    }

    pub(super) fn stats() -> AppendStats {
        AppendStats {
            bytes: BYTES.with(Cell::get),
            allocations: ALLOCATIONS.with(Cell::get),
            appends: APPENDS.with(Cell::get),
            appended_bytes: APPENDED_BYTES.with(Cell::get),
        }
    }

    pub(super) fn reset() {
        BYTES.with(|cell| cell.set(0));
        ALLOCATIONS.with(|cell| cell.set(0));
        APPENDS.with(|cell| cell.set(0));
        APPENDED_BYTES.with(|cell| cell.set(0));
    }
}

/// Requested bytes and operations for one charged `LinkedList` page node.
///
/// The test derives this from the allocator instead of assuming the 64-bit
/// layout, so the one-node allowance and page-count assertions stay portable.
#[cfg(test)]
fn retained_page_charge() -> u64 {
    let ((), stats) = crate::test_alloc::measure(|| {
        let mut pages = LinkedList::new();
        pages.push_back(RetainedTextPage {
            len: RETAINED_TEXT_PAGE_BYTES as u8,
            bytes: [0; RETAINED_TEXT_PAGE_BYTES],
        });
        std::hint::black_box(&pages);
    });
    assert_eq!(stats.count, 1, "one page node is one allocation");
    assert_eq!(stats.realloc_count, 0, "a new page node does not realloc");
    stats.bytes
}

/// Small replies stay in a fixed inline prefix, so a one-byte stream allocates
/// nothing and the first page starts only when the prefix spills. The prefix
/// is not copied into a page on spill: it remains in place and the pages hold
/// only the bytes after it.
const RETAINED_TEXT_PREFIX_BYTES: usize = 64;

/// A page node also owns the two list links; with a 96-byte payload the whole
/// node requests 120 bytes on a 64-bit target, so one full fixture delta
/// allocates at most one node and no node grows later.
struct RetainedText {
    /// Ordered so the inline prefix is last: the list and length fit before
    /// it and the whole value stays smaller than putting the prefix first.
    pages: LinkedList<RetainedTextPage>,
    /// The stream ledger caps retained bytes at 16 MiB, so a 32-bit exact
    /// length keeps this value smaller in the item map.
    len: u32,
    prefix_len: u8,
    prefix: [u8; RETAINED_TEXT_PREFIX_BYTES],
}

impl Default for RetainedText {
    fn default() -> Self {
        Self {
            pages: LinkedList::new(),
            len: 0,
            prefix_len: 0,
            prefix: [0; RETAINED_TEXT_PREFIX_BYTES],
        }
    }
}

impl RetainedText {
    fn is_empty(&self) -> bool {
        self.len == 0
    }

    fn len(&self) -> usize {
        self.len as usize
    }

    fn push_str(&mut self, text: &str) {
        if text.is_empty() {
            return;
        }
        #[cfg(test)]
        let alloc_before = retained_alloc_probe::begin();
        self.len = self
            .len
            .saturating_add(u32::try_from(text.len()).unwrap_or(u32::MAX));
        let mut remaining = text.as_bytes();
        let used = usize::from(self.prefix_len);
        if used < RETAINED_TEXT_PREFIX_BYTES {
            let take = (RETAINED_TEXT_PREFIX_BYTES - used).min(remaining.len());
            self.prefix[used..used + take].copy_from_slice(&remaining[..take]);
            self.prefix_len += take as u8;
            remaining = &remaining[take..];
        }
        if let Some(page) = self.pages.back_mut() {
            let used = usize::from(page.len);
            let take = (RETAINED_TEXT_PAGE_BYTES - used).min(remaining.len());
            page.bytes[used..used + take].copy_from_slice(&remaining[..take]);
            page.len += take as u8;
            remaining = &remaining[take..];
        }
        while !remaining.is_empty() {
            let take = remaining.len().min(RETAINED_TEXT_PAGE_BYTES);
            let mut page = RetainedTextPage {
                len: take as u8,
                bytes: [0; RETAINED_TEXT_PAGE_BYTES],
            };
            page.bytes[..take].copy_from_slice(&remaining[..take]);
            self.pages.push_back(page);
            remaining = &remaining[take..];
        }
        #[cfg(test)]
        retained_alloc_probe::record(alloc_before, text.len());
    }

    fn eq_str(&self, other: &str) -> bool {
        if self.len() != other.len() {
            return false;
        }
        let other = other.as_bytes();
        let prefix = &self.prefix[..usize::from(self.prefix_len)];
        if prefix != &other[..prefix.len()] {
            return false;
        }
        let mut offset = prefix.len();
        for page in &self.pages {
            let len = usize::from(page.len);
            if page.bytes[..len] != other[offset..offset + len] {
                return false;
            }
            offset += len;
        }
        offset == other.len()
    }

    /// Join the prefix and pages once, only where a contiguous string is
    /// required. The pages are released as soon as the joined string takes
    /// ownership.
    fn into_string(self) -> String {
        let mut bytes = Vec::with_capacity(self.len());
        bytes.extend_from_slice(&self.prefix[..usize::from(self.prefix_len)]);
        for page in self.pages {
            bytes.extend_from_slice(&page.bytes[..usize::from(page.len)]);
        }
        String::from_utf8(bytes).expect("retained text pages hold valid UTF-8")
    }
}

/// One runtime-decoded source frame or end of stream. The runtime has already
/// removed SSE framing and parsed the JSON exactly once.
pub enum ParsedFrame<'a> {
    Json {
        event: Option<&'a str>,
        value: &'a Value,
    },
    /// The source sent a `[DONE]` marker.
    Done,
    /// The source reached EOF without a partial line or unclosed event.
    CleanEof,
}

/// One target-encoder output batch. The overwhelmingly common call is a single
/// frame (one text delta, one done record), so one frame is stored inline and
/// no `Vec` container is allocated for it. Multiple frames keep the general
/// vector shape.
#[derive(Debug, Default)]
pub(crate) struct FrameBatch {
    one: Option<Vec<u8>>,
    many: Vec<Vec<u8>>,
}

impl FrameBatch {
    fn is_empty(&self) -> bool {
        self.one.is_none() && self.many.is_empty()
    }

    fn len(&self) -> usize {
        usize::from(self.one.is_some()) + self.many.len()
    }

    fn push(&mut self, frame: Vec<u8>) {
        if let Some(first) = self.one.take() {
            // Four slots cover the Responses lifecycle plus one item's open
            // frames without a second growth on the first text event.
            let mut many = Vec::with_capacity(4);
            many.push(first);
            many.push(frame);
            self.many = many;
        } else if self.many.is_empty() {
            self.one = Some(frame);
        } else {
            self.many.push(frame);
        }
    }

    pub(crate) fn into_vec(self) -> Vec<Vec<u8>> {
        match self.one {
            Some(frame) => vec![frame],
            None => self.many,
        }
    }

    fn wire_bytes(&self) -> usize {
        self.one.iter().chain(self.many.iter()).map(Vec::len).sum()
    }
}

impl From<Vec<Vec<u8>>> for FrameBatch {
    fn from(mut frames: Vec<Vec<u8>>) -> Self {
        if frames.is_empty() {
            Self::default()
        } else if frames.len() == 1 {
            Self {
                one: frames.pop(),
                many: Vec::new(),
            }
        } else {
            Self {
                one: None,
                many: frames,
            }
        }
    }
}

impl IntoIterator for FrameBatch {
    type Item = Vec<u8>;
    type IntoIter = std::iter::Chain<std::option::IntoIter<Vec<u8>>, std::vec::IntoIter<Vec<u8>>>;

    fn into_iter(self) -> Self::IntoIter {
        self.one.into_iter().chain(self.many)
    }
}

impl<'a> IntoIterator for &'a FrameBatch {
    type Item = &'a Vec<u8>;
    type IntoIter = std::iter::Chain<std::option::Iter<'a, Vec<u8>>, std::slice::Iter<'a, Vec<u8>>>;

    fn into_iter(self) -> Self::IntoIter {
        self.one.iter().chain(self.many.iter())
    }
}

impl Extend<Vec<u8>> for FrameBatch {
    fn extend<T: IntoIterator<Item = Vec<u8>>>(&mut self, frames: T) {
        for frame in frames {
            self.push(frame);
        }
    }
}

impl std::ops::Index<usize> for FrameBatch {
    type Output = Vec<u8>;

    fn index(&self, index: usize) -> &Self::Output {
        match &self.one {
            Some(frame) => {
                assert_eq!(index, 0, "single-frame batch has one index");
                frame
            }
            None => &self.many[index],
        }
    }
}

/// Output of one target-encoder operation. `semantic` is true only when the
/// frames carry actual downstream content (or the genuine terminal); a FIFO
/// placeholder or a usage-only observation is not safe to commit.
#[derive(Debug, Default)]
pub(crate) struct Encoded {
    pub(crate) frames: FrameBatch,
    pub(crate) semantic: bool,
    pub(crate) terminal: bool,
}

impl Encoded {
    fn new(frames: impl Into<FrameBatch>, semantic: bool) -> Self {
        Self {
            frames: frames.into(),
            semantic,
            terminal: false,
        }
    }

    fn one(frame: Vec<u8>, semantic: bool) -> Self {
        Self {
            frames: FrameBatch {
                one: Some(frame),
                many: Vec::new(),
            },
            semantic,
            terminal: false,
        }
    }

    fn terminal(frames: impl Into<FrameBatch>) -> Self {
        Self {
            frames: frames.into(),
            semantic: true,
            terminal: true,
        }
    }
}

/// One bounded piece of translated output. A source frame may take multiple
/// pulls; a single SSE event need not fit in one downstream transport chunk.
///
/// `frames` are complete downstream SSE frames, ready to write after the
/// runtime's header decision. `semantic` is true only when this step contains
/// actual downstream content (or the genuine terminal); a buffered start or a
/// usage-only observation is not safe to commit. `terminal` is true only when
/// the source's genuine completion was converted and the target terminal was
/// emitted.
#[derive(Debug, Default)]
pub struct StreamStep {
    frames: FrameBatch,
    pub semantic: bool,
    pub terminal: bool,
    /// Only the final frame in a Messages step carries deferred content.
    lease: Option<BudgetLease>,
}

impl StreamStep {
    pub fn wire_len(&self) -> usize {
        self.frames.wire_bytes()
    }

    /// Transfer the reservation without copying; slicing/cloning the Bytes
    /// retains its owner until the last downstream reference is dropped.
    pub fn into_frames(self) -> impl Iterator<Item = Bytes> {
        let Self {
            frames, mut lease, ..
        } = self;
        let last = frames.len().saturating_sub(1);
        frames.into_iter().enumerate().map(move |(index, frame)| {
            match if index == last { lease.take() } else { None } {
                Some(lease) => Bytes::from_owner(LeasedFrame {
                    bytes: frame,
                    _lease: lease,
                }),
                None => Bytes::from(frame),
            }
        })
    }
}

/// Translates one streaming response between Chat, Responses and Messages.
///
/// `public_model` is the model name the client must observe; `response_id` is
/// the runtime's stable identity for this response. Generated item IDs use the
/// source ID when present and a deterministic stream-local fallback otherwise.
pub struct StreamTranslator {
    decoder: Decoder,
    encoder: Encoder,
    events: EventList,
    /// The source's genuine terminal frame was consumed; no more source frames
    /// may be pushed.
    done: bool,
    finish_pending: bool,
}

impl StreamTranslator {
    pub fn new(from: Protocol, to: Protocol, public_model: &str, response_id: &str) -> Self {
        Self::with_limits(
            from,
            to,
            public_model,
            response_id,
            DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES,
            Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES)),
        )
    }

    /// Build a translator that owns the selected attempt's tool-name alias
    /// map. It uses the same default interleaving limits as [`Self::new`].
    pub fn new_with_tool_names(
        from: Protocol,
        to: Protocol,
        public_model: &str,
        response_id: &str,
        tool_names: ToolNameMap,
    ) -> Self {
        Self::with_limits_and_tool_names(
            from,
            to,
            public_model,
            response_id,
            DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES,
            Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES)),
            tool_names,
        )
    }

    /// Build a translator with explicit interleaving limits. `budget` is
    /// normally one `Arc` shared by the runtime so concurrent streams cannot
    /// retain more than [`MAX_IN_FLIGHT_WAITING_BYTES`] of waiting payload in
    /// total. `max_waiting_tool_bytes` applies per stream to tool arguments
    /// that are waiting behind an earlier block.
    pub fn with_limits(
        from: Protocol,
        to: Protocol,
        public_model: &str,
        response_id: &str,
        max_waiting_tool_bytes: usize,
        budget: Arc<InFlightByteBudget>,
    ) -> Self {
        Self::with_limits_and_tool_names(
            from,
            to,
            public_model,
            response_id,
            max_waiting_tool_bytes,
            budget,
            ToolNameMap::default(),
        )
    }

    /// Build a translator with explicit interleaving limits and the selected
    /// attempt's tool-name alias map.
    #[allow(clippy::too_many_arguments)]
    pub fn with_limits_and_tool_names(
        from: Protocol,
        to: Protocol,
        public_model: &str,
        response_id: &str,
        max_waiting_tool_bytes: usize,
        budget: Arc<InFlightByteBudget>,
        tool_names: ToolNameMap,
    ) -> Self {
        Self {
            decoder: Decoder::new(
                from,
                from != to,
                from == Protocol::OpenAiChat
                    && matches!(to, Protocol::OpenAiResponses | Protocol::AnthropicMessages),
            ),
            encoder: Encoder::new(
                to,
                from,
                public_model,
                response_id,
                max_waiting_tool_bytes,
                budget,
                tool_names,
            ),
            events: EventList::none(),
            done: false,
            finish_pending: false,
        }
    }

    /// Decode a complete source frame (including validation of terminal
    /// snapshots), then pull its first output. Drain to `None` before pushing
    /// the next source frame.
    pub fn push(&mut self, frame: ParsedFrame<'_>) -> Result<StreamStep, AdapterError> {
        if self.done {
            return Err(AdapterError::new(
                "source stream was used after its terminal frame",
            ));
        }
        if !self.events.is_empty() {
            return Err(AdapterError::new("translated source frame was not drained"));
        }
        let (events, source_terminal) = match frame {
            ParsedFrame::Json { event, value } => self.decoder.decode(event, value),
            ParsedFrame::Done => self.decoder.done().map(|events| (events, true)),
            ParsedFrame::CleanEof => match &mut self.decoder {
                Decoder::Gemini(d) => d.finish_at_eof().map(|()| (EventList::none(), true)),
                _ => Err(AdapterError::new(
                    "the source protocol requires an explicit terminal",
                )),
            },
        }
        .inspect_err(|_| {
            // A failed stream must not keep waiting payload reserved until the
            // runtime happens to drop the translator.
            self.abort();
        })?;
        self.events = events;
        self.done = source_terminal;
        self.finish_pending = source_terminal;
        Ok(self.drain()?.unwrap_or_default())
    }

    fn next_output(&mut self) -> Result<Option<Encoded>, AdapterError> {
        let mut step = self.encoder.drain()?;
        while step.frames.is_empty() {
            if let Some(event) = self.events.next_event() {
                step = self.encoder.encode(event)?;
            } else if std::mem::take(&mut self.finish_pending) {
                step = self.encoder.finish()?;
            } else {
                self.events = EventList::none();
                return Ok(None);
            }
        }
        Ok(Some(step))
    }

    /// Pull the next bounded output after sending the previous step. This
    /// includes promoted blocks, source-frame fan-out, and terminal closes.
    pub fn drain(&mut self) -> Result<Option<StreamStep>, AdapterError> {
        let Some(step) = self.next_output().inspect_err(|_| self.abort())? else {
            return Ok(None);
        };
        Ok(Some(StreamStep {
            frames: step.frames,
            semantic: step.semantic,
            terminal: step.terminal,
            lease: self.encoder.take_lease(),
        }))
    }

    /// Release every deferred reservation immediately. The runtime calls this
    /// before it awaits a terminal error frame, so a slow client cannot keep
    /// refused waiting payload charged while the error is queued.
    pub fn abort(&mut self) {
        self.done = true;
        self.events = EventList::none();
        self.finish_pending = false;
        self.encoder.abort();
    }
}

/// Render a runtime-classified stream failure in the downstream protocol's SSE
/// error envelope. `code` and `message` must already be the runtime's fixed,
/// sanitized vocabulary; this function only shapes the wire.
pub fn stream_error_frame(to: Protocol, code: &str, message: &str) -> Vec<u8> {
    match to {
        Protocol::OpenAiChat => {
            let value = json!({
                "error": {
                    "message": message,
                    "type": "api_error",
                    "param": null,
                    "code": code,
                }
            });
            encode_event(None, &value.to_string())
        }
        Protocol::OpenAiResponses => {
            let value = json!({
                "type": "error",
                "code": code,
                "message": message,
                "param": null,
            });
            encode_event(Some("error"), &value.to_string())
        }
        Protocol::AnthropicMessages => {
            let value = json!({
                "type": "error",
                "error": {
                    "type": "api_error",
                    "message": message,
                    "code": code,
                }
            });
            encode_event(Some("error"), &value.to_string())
        }
        Protocol::Gemini => {
            let value = json!({
                "error": {
                    "code": 500,
                    "message": message,
                    "status": "INTERNAL",
                }
            });
            encode_event(None, &value.to_string())
        }
        Protocol::Ollama => {
            serde_json::to_vec(&json!({"error": message})).expect("a JSON string always serializes")
        }
    }
}

// ---------------------------------------------------------------------------
// Shared IR
// ---------------------------------------------------------------------------

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Finish {
    Stop,
    Length,
    ToolCalls,
    ContentFilter,
    Refusal,
}

impl Finish {
    fn chat_reason(self) -> &'static str {
        match self {
            Finish::Length => "length",
            Finish::ToolCalls => "tool_calls",
            Finish::ContentFilter | Finish::Refusal => "content_filter",
            Finish::Stop => "stop",
        }
    }

    fn messages_reason(self, stop_sequence: Option<&str>) -> &'static str {
        match self {
            Finish::Length => "max_tokens",
            Finish::ToolCalls => "tool_use",
            Finish::ContentFilter | Finish::Refusal => "refusal",
            Finish::Stop if stop_sequence.is_some_and(|s| !s.is_empty()) => "stop_sequence",
            Finish::Stop => "end_turn",
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) struct Tokens {
    pub(crate) input: Option<u64>,
    pub(crate) output: Option<u64>,
    pub(crate) cached_read: Option<u64>,
    pub(crate) cache_write: Option<u64>,
    pub(crate) reasoning: Option<u64>,
}

impl Tokens {
    fn merge(&mut self, next: Tokens) {
        if next.input.is_some() {
            self.input = next.input;
        }
        if next.output.is_some() {
            self.output = next.output;
        }
        if next.cached_read.is_some() {
            self.cached_read = next.cached_read;
        }
        if next.cache_write.is_some() {
            self.cache_write = next.cache_write;
        }
        if next.reasoning.is_some() {
            self.reasoning = next.reasoning;
        }
    }

    fn is_empty(self) -> bool {
        self.input.is_none()
            && self.output.is_none()
            && self.cached_read.is_none()
            && self.cache_write.is_none()
            && self.reasoning.is_none()
    }
}

/// A source-visible streaming block. IDs are monotonic within one response, so
/// ordering by ID is ordering by source block start.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub(crate) struct BlockId(pub(crate) u64);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum BlockKind {
    Text,
    Thinking,
    Tool,
}

#[derive(Debug)]
pub(crate) enum Event {
    Start,
    /// A source block has genuinely started. It carries no content yet, so a
    /// target may install a FIFO placeholder without committing the stream.
    BlockStart {
        block: BlockId,
        kind: BlockKind,
    },
    Text {
        block: BlockId,
        text: String,
        /// A Gemini `thoughtSignature` attached to this visible text part.
        signature: Option<String>,
    },
    Thinking {
        block: BlockId,
        text: String,
    },
    Signature {
        block: BlockId,
        signature: String,
    },
    Opaque {
        block: BlockId,
        data: String,
    },
    /// One assistant output image. Exactly one source is set: `data` with
    /// `media_type` for an inline image, or `url` for an HTTPS reference. A
    /// source the cross decoder cannot carry as bytes (an unsupported inline
    /// format, `http://` or an HTTPS reference) is the empty-source fixed
    /// notice: all three fields are empty and the target never receives the
    /// source URL or payload. A Responses target emits a carried inline image
    /// as an `image_generation_call`; Messages and an empty or URL source emit
    /// one fixed notice instead.
    Image {
        block: BlockId,
        media_type: String,
        data: String,
        url: String,
    },
    ToolStart {
        block: BlockId,
        index: usize,
        id: String,
        name: String,
        /// A Gemini `thoughtSignature` attached to this function-call part.
        signature: Option<String>,
    },
    /// A native Responses function-call namespace. It arrives before the
    /// matching [`Event::ToolStart`] (or updates an already-started tool when
    /// a later source item carries it) and is internal to the translation: a
    /// non-Responses target drops it, while the Responses target restores it
    /// together with the original name.
    ToolNamespace {
        index: usize,
        namespace: String,
    },
    ToolArgs {
        block: BlockId,
        index: usize,
        text: String,
    },
    /// The source has genuinely finished this block. EOF alone never produces
    /// one.
    BlockEnd {
        block: BlockId,
    },
    /// A Responses assistant-message phase was observed or changed. It carries
    /// no content and never opens an item; the target applies it to the item
    /// identified by `block`. Protocols without an assistant phase ignore it.
    Phase {
        block: BlockId,
        phase: ResponsePhase,
    },
    Usage(Tokens),
    Finish {
        finish: Finish,
        stop_sequence: Option<String>,
        /// Finite Responses `input_transformations` reasons from the source
        /// finish record, in source order. Ids and free text are never kept.
        input_transformations: Vec<InputTransformation>,
    },
}

/// A decoder's ordered events for one source frame. Text deltas are by far the
/// common case, so one or two events stay inline and avoid a per-frame `Vec`
/// allocation. Larger fan-out keeps the general vector shape.
#[derive(Debug)]
pub(crate) enum EventList {
    None,
    One(Event),
    Two(Event, Event),
    Many(std::vec::IntoIter<Event>),
}

impl EventList {
    fn none() -> Self {
        Self::None
    }

    fn one(event: Event) -> Self {
        Self::One(event)
    }

    fn two(first: Event, second: Event) -> Self {
        Self::Two(first, second)
    }

    fn optional(event: Option<Event>) -> Self {
        event.map_or(Self::None, Self::One)
    }

    fn many(events: Vec<Event>) -> Self {
        if events.is_empty() {
            Self::None
        } else {
            Self::Many(events.into_iter())
        }
    }

    fn is_empty(&self) -> bool {
        match self {
            Self::None => true,
            Self::One(_) | Self::Two(_, _) => false,
            Self::Many(events) => events.as_slice().is_empty(),
        }
    }

    fn next_event(&mut self) -> Option<Event> {
        match self {
            Self::None => None,
            Self::One(_) | Self::Two(_, _) => match std::mem::replace(self, Self::None) {
                Self::One(event) => Some(event),
                Self::Two(first, second) => {
                    *self = Self::One(second);
                    Some(first)
                }
                _ => unreachable!("the match arm proves a one- or two-event list"),
            },
            Self::Many(events) => events.next(),
        }
    }

    pub(crate) fn len(&self) -> usize {
        match self {
            Self::None => 0,
            Self::One(_) => 1,
            Self::Two(..) => 2,
            Self::Many(events) => events.len(),
        }
    }
}

impl IntoIterator for EventList {
    type Item = Event;
    type IntoIter = std::vec::IntoIter<Event>;

    fn into_iter(self) -> Self::IntoIter {
        match self {
            Self::None => Vec::new().into_iter(),
            Self::One(event) => vec![event].into_iter(),
            Self::Two(first, second) => vec![first, second].into_iter(),
            Self::Many(events) => events,
        }
    }
}

// ---------------------------------------------------------------------------
// Source decoders
// ---------------------------------------------------------------------------

/// Cross-wire tolerance for one source stream.
///
/// Unknown object members are ignored, an explicit null is an omitted member,
/// an unknown enum falls back to its finite default, and an unknown semantic
/// variant (content part, tool call, role or extension-only event) is skipped
/// without inventing a replacement. This state records that a skipped variant
/// carried semantics we could not represent. If the stream then reaches its
/// genuine terminal with no usable content at all, the conversion fails with
/// a fixed category and schema path instead of completing an empty answer.
#[derive(Default)]
struct Tolerance {
    skipped: Option<AdapterSchema>,
    usable: bool,
}

impl Tolerance {
    fn skip(&mut self, schema: AdapterSchema) {
        if self.skipped.is_none() {
            self.skipped = Some(schema);
        }
    }

    fn usable(&mut self) {
        self.usable = true;
    }

    fn check(&self, protocol: &'static str) -> Result<(), AdapterError> {
        match self.skipped {
            Some(schema) if !self.usable => Err(AdapterError::no_usable_content(schema, protocol)),
            _ => Ok(()),
        }
    }
}

pub(crate) enum Decoder {
    Chat(ChatDecoder),
    Responses(ResponsesDecoder),
    Messages(MessagesDecoder),
    Gemini(GeminiDecoder),
    Ollama(OllamaDecoder),
}

impl Decoder {
    /// Build one source decoder. Cross-wire translation is tolerant; a
    /// same-protocol translation keeps the strict source gates and defaults
    /// the same-wire forwarding and projection contracts already rely on.
    pub(crate) fn new(protocol: Protocol, tolerant: bool, allow_images: bool) -> Self {
        match protocol {
            Protocol::OpenAiChat => Self::Chat(ChatDecoder::with_tolerance(tolerant, allow_images)),
            Protocol::OpenAiResponses => {
                Self::Responses(ResponsesDecoder::with_tolerance(tolerant))
            }
            Protocol::AnthropicMessages => {
                Self::Messages(MessagesDecoder::with_tolerance(tolerant))
            }
            Protocol::Gemini => Self::Gemini(GeminiDecoder::with_tolerance(tolerant)),
            Protocol::Ollama => Self::Ollama(OllamaDecoder::with_tolerance(tolerant)),
        }
    }
    pub(crate) fn decode(
        &mut self,
        event: Option<&str>,
        value: &Value,
    ) -> Result<(EventList, bool), AdapterError> {
        match self {
            Decoder::Chat(d) => d.decode(event, value),
            Decoder::Responses(d) => d.decode(event, value),
            Decoder::Messages(d) => d.decode(event, value),
            Decoder::Gemini(d) => d
                .decode(event, value)
                .map(|(events, terminal)| (EventList::many(events), terminal)),
            Decoder::Ollama(d) => d
                .decode(event, value)
                .map(|(events, terminal)| (EventList::many(events), terminal)),
        }
    }

    pub(crate) fn done(&mut self) -> Result<EventList, AdapterError> {
        match self {
            Decoder::Chat(d) => d.done().map(EventList::many),
            Decoder::Responses(_) | Decoder::Messages(_) => Err(AdapterError::new(
                "the source protocol ends with a typed terminal event, not an end marker",
            )),
            Decoder::Gemini(_) => Err(AdapterError::new("gemini does not use a [DONE] marker")),
            Decoder::Ollama(d) => d.done().map(EventList::many),
        }
    }

    /// Validate a source stream that legitimately ends at bare EOF. Only Gemini
    /// currently streams without a typed terminal frame.
    pub(crate) fn finish_at_eof(&mut self) -> Result<(), AdapterError> {
        match self {
            Decoder::Gemini(d) => d.finish_at_eof(),
            _ => Err(AdapterError::new(
                "the source protocol requires an explicit terminal",
            )),
        }
    }
}

#[derive(Default)]
pub(crate) struct ChatDecoder {
    started: bool,
    finished: bool,
    refusal: bool,
    next_tool: usize,
    next_block: u64,
    /// Source `tool_calls[].index` -> current tool call identity.
    tools: BTreeMap<usize, ChatTool>,
    /// Tool blocks are held open until the genuine finish reason: Chat has no
    /// per-tool end event, so a later block may not be promoted earlier.
    open_tools: BTreeSet<BlockId>,
    content: Option<(BlockId, BlockKind)>,
    next_generated_id: usize,
    tolerance: Tolerance,
    tolerant: bool,
    /// Image output is admitted only for the exact Chat-to-Responses and
    /// Chat-to-Messages cross-wire pairs.
    allow_images: bool,
}

#[derive(Clone)]
struct ChatTool {
    id: String,
    ordinal: usize,
    block: BlockId,
    /// The variant was skipped as unknown. Later fragments at the same source
    /// index stay skipped instead of becoming a second tool start.
    skipped: bool,
}

impl ChatDecoder {
    fn with_tolerance(tolerant: bool, allow_images: bool) -> Self {
        Self {
            tolerant,
            allow_images,
            ..Self::default()
        }
    }

    fn decode(
        &mut self,
        event: Option<&str>,
        value: &Value,
    ) -> Result<(EventList, bool), AdapterError> {
        if !self.tolerant && event.is_some() {
            return Err(AdapterError::new(
                "openai-chat stream frame carried an unexpected event name",
            ));
        }
        if value.as_str() == Some("[DONE]") {
            return Ok((self.done().map(EventList::many)?, true));
        }
        let object = as_object(value, "openai-chat stream frame")?;
        if object.get("error").is_some_and(|v| !v.is_null()) {
            return Err(AdapterError::upstream_failed(
                "upstream reported an openai-chat stream error",
            ));
        }
        if let Some(events) = self.fast_text_delta(object)? {
            return Ok((events, false));
        }
        let mut events = Vec::new();
        if !self.started {
            self.started = true;
            events.push(Event::Start);
        }

        if let Some(raw_choices) = object.get("choices") {
            if !raw_choices.is_null() || !self.tolerant {
                let choices = as_array(raw_choices, "choices")?;
                if choices.len() > 1 {
                    return Err(AdapterError::new(
                        "openai-chat stream carries more than one choice",
                    ));
                }
                if let Some(choice) = choices.first() {
                    events.extend(self.choice(choice)?);
                }
            }
        }

        if let Some(usage) = parse_chat_usage(object)? {
            events.push(Event::Usage(usage));
        }
        Ok((EventList::many(events), false))
    }

    /// The agent-shaped stream spends almost every frame on one non-empty
    /// content delta. Accept only that exact shape here; every other key,
    /// type or terminal transition falls back to the general validator.
    fn fast_text_delta(
        &mut self,
        object: &Map<String, Value>,
    ) -> Result<Option<EventList>, AdapterError> {
        if !self.started || self.finished || object.contains_key("usage") {
            return Ok(None);
        }
        let Some(choices) = object.get("choices").and_then(Value::as_array) else {
            return Ok(None);
        };
        if choices.len() != 1 {
            return Ok(None);
        }
        let Some(choice) = choices[0].as_object() else {
            return Ok(None);
        };
        match choice.get("finish_reason") {
            None | Some(Value::Null) => {}
            Some(Value::String(reason)) if reason.is_empty() => {}
            Some(_) => return Ok(None),
        }
        let Some(delta) = choice.get("delta").and_then(Value::as_object) else {
            return Ok(None);
        };
        if delta.len() != 1 {
            return Ok(None);
        }
        let Some(text) = delta.get("content").and_then(Value::as_str) else {
            return Ok(None);
        };
        if text.is_empty() {
            return Ok(Some(EventList::none()));
        }
        let text = text.to_string();
        self.tolerance.usable();
        Ok(Some(match self.content {
            Some((block, BlockKind::Text)) => EventList::one(Event::Text {
                block,
                text,
                signature: None,
            }),
            None => {
                let block = self.allocate_block();
                self.content = Some((block, BlockKind::Text));
                EventList::two(
                    Event::BlockStart {
                        block,
                        kind: BlockKind::Text,
                    },
                    Event::Text {
                        block,
                        text,
                        signature: None,
                    },
                )
            }
            Some(_) => return Ok(None),
        }))
    }

    fn allocate_block(&mut self) -> BlockId {
        let block = BlockId(self.next_block);
        self.next_block += 1;
        block
    }

    fn end_content(&mut self, events: &mut Vec<Event>) {
        if let Some((block, _)) = self.content.take() {
            events.push(Event::BlockEnd { block });
        }
    }

    fn push_content(&mut self, kind: BlockKind, text: &str, events: &mut Vec<Event>) {
        if text.is_empty() {
            return;
        }
        self.tolerance.usable();
        let block = match self.content {
            Some((block, open)) if open == kind => block,
            _ => {
                self.end_content(events);
                let block = self.allocate_block();
                self.content = Some((block, kind));
                events.push(Event::BlockStart { block, kind });
                block
            }
        };
        events.push(match kind {
            BlockKind::Text => Event::Text {
                block,
                text: text.to_string(),
                signature: None,
            },
            BlockKind::Thinking => Event::Thinking {
                block,
                text: text.to_string(),
            },
            BlockKind::Tool => unreachable!("content helper never opens a tool block"),
        });
    }

    fn end_open_blocks(&mut self, events: &mut Vec<Event>) {
        self.end_content(events);
        let tools = std::mem::take(&mut self.open_tools);
        for block in tools {
            events.push(Event::BlockEnd { block });
        }
    }

    /// Decode one Chat content array. Text parts keep the ordinary text block;
    /// an image part is a complete output item of its own.
    fn content_parts(
        &mut self,
        parts: &[Value],
        events: &mut Vec<Event>,
    ) -> Result<(), AdapterError> {
        let mut has_image = false;
        for value in parts {
            let part = as_object(value, "openai-chat content part")?;
            let kind = match part.get("type") {
                None | Some(Value::Null) => {
                    if self.tolerant {
                        self.tolerance.skip(AdapterSchema::ChatContentPart);
                        continue;
                    }
                    return Err(AdapterError::new(
                        "openai-chat content part type is required",
                    ));
                }
                Some(Value::String(kind)) => kind.as_str(),
                Some(_) => {
                    return Err(AdapterError::new(
                        "openai-chat content part type must be a string",
                    ))
                }
            };
            match kind {
                "text" => {
                    let text = opt_str(part, "text")?.unwrap_or("");
                    if !text.is_empty() {
                        self.push_content(BlockKind::Text, text, events);
                    }
                }
                "image_url" => {
                    let Some((media_type, data, url)) = self.image_value(part)? else {
                        return Err(AdapterError::new(
                            "openai-chat image source is not supported",
                        ));
                    };
                    self.push_image(media_type, data, url, events);
                    has_image = true;
                }
                _ => {
                    if self.tolerant {
                        self.tolerance.skip(AdapterSchema::ChatContentPart);
                        continue;
                    }
                    return Err(AdapterError::new(
                        "openai-chat content part type is not supported",
                    ));
                }
            }
        }
        if !has_image {
            return Err(AdapterError::new(
                "openai-chat delta content must be a string",
            ));
        }
        Ok(())
    }

    /// Decode Chat's `images` extension. Each element is a complete image; the
    /// target decides whether it becomes an image item or the fixed notice.
    fn images(&mut self, images: &[Value], events: &mut Vec<Event>) -> Result<(), AdapterError> {
        for value in images {
            let image = as_object(value, "openai-chat image")?;
            match opt_str(image, "type")? {
                Some("image_url") | None => {}
                Some(_) => {
                    // The extension keeps its previous ignored behavior for
                    // any variant this conversion does not recognize.
                    continue;
                }
            }
            if let Some((media_type, data, url)) = self.image_value(image)? {
                if self.finished {
                    return Err(AdapterError::new(
                        "openai-chat stream carried content after its finish reason",
                    ));
                }
                self.push_image(media_type, data, url, events);
            }
        }
        Ok(())
    }

    /// Read one Chat image source. Only inline `data:image/...` and ordinary
    /// HTTPS references are recognized. The caller decides whether other
    /// sources are ignored (`images`) or rejected (a content part). A
    /// well-formed source outside the supported image set — an unlisted inline
    /// format, `http://`, or an HTTPS reference — is returned as the
    /// empty-source event the target renders as its fixed notice; no URL or
    /// bytes are retained for it.
    fn image_value(
        &self,
        part: &Map<String, Value>,
    ) -> Result<Option<(String, String, String)>, AdapterError> {
        let Some(raw_image) = part.get("image_url").filter(|value| !value.is_null()) else {
            if self.tolerant {
                return Ok(None);
            }
            return Err(AdapterError::new("openai-chat image source is required"));
        };
        let reference = match raw_image {
            Value::String(reference) => reference.clone(),
            Value::Object(image) => match image.get("url") {
                None | Some(Value::Null) => {
                    if self.tolerant {
                        return Ok(None);
                    }
                    return Err(AdapterError::new("openai-chat image url is required"));
                }
                Some(Value::String(url)) => url.clone(),
                Some(_) => return Err(AdapterError::new("openai-chat image url must be a string")),
            },
            _ => {
                return Err(AdapterError::new(
                    "openai-chat image source must be an object or a string",
                ))
            }
        };
        if reference.is_empty() {
            if self.tolerant {
                return Ok(None);
            }
            return Err(AdapterError::new("openai-chat image url must not be empty"));
        }
        match crate::media::chat_response_image_from_wire_source_owned(reference) {
            Ok(None) => Ok(Some((String::new(), String::new(), String::new()))),
            Ok(Some(image)) => Ok(Some((image.media_type, image.data, image.url))),
            Err(_) if self.tolerant => Ok(None),
            Err(_) => Err(AdapterError::new(
                "openai-chat image source is not supported",
            )),
        }
    }

    fn push_image(
        &mut self,
        media_type: String,
        data: String,
        url: String,
        events: &mut Vec<Event>,
    ) {
        self.tolerance.usable();
        self.end_content(events);
        let block = self.allocate_block();
        events.push(Event::Image {
            block,
            media_type,
            data,
            url,
        });
    }

    fn choice(&mut self, value: &Value) -> Result<Vec<Event>, AdapterError> {
        let choice = as_object(value, "openai-chat choice")?;
        let mut events = Vec::new();
        if let Some(raw_delta) = choice.get("delta") {
            if !raw_delta.is_null() {
                let delta = as_object(raw_delta, "openai-chat delta")?;
                let content_after_finish = if self.tolerant {
                    chat_delta_has_content(delta)
                } else {
                    !chat_delta_is_empty(delta)
                };
                if self.finished && content_after_finish {
                    return Err(AdapterError::new(
                        "openai-chat stream carried content after its finish reason",
                    ));
                }
                // A role marker is metadata. An unknown or non-assistant role
                // is not converted into a different role; it simply carries no
                // content and the frame's usable siblings still convert. The
                // strict same-protocol path keeps its historical rejection.
                if let Some(role) = opt_str(delta, "role")? {
                    if !self.tolerant && role != "assistant" {
                        return Err(AdapterError::new("openai-chat delta role is not assistant"));
                    }
                }
                // `reasoning_content` is canonical. Cross-wire accepts the
                // `reasoning` alias only when the canonical member is absent
                // or null; the strict same-protocol path keeps the historical
                // either-or shape and rejects both members.
                let reasoning = if self.tolerant {
                    match (delta.get("reasoning_content"), delta.get("reasoning")) {
                        (Some(value), _) if !value.is_null() => {
                            opt_string_value(value, "reasoning_content")?
                        }
                        (_, Some(value)) if !value.is_null() => {
                            opt_string_value(value, "reasoning")?
                        }
                        _ => None,
                    }
                } else {
                    match (delta.get("reasoning_content"), delta.get("reasoning")) {
                        (Some(_), Some(_)) => {
                            return Err(AdapterError::new(
                                "openai-chat delta carries two reasoning fields",
                            ));
                        }
                        (Some(value), None) | (None, Some(value)) => {
                            opt_string_value(value, "reasoning")?
                        }
                        (None, None) => None,
                    }
                };
                if let Some(text) = reasoning.filter(|s| !s.is_empty()) {
                    self.push_content(BlockKind::Thinking, text, &mut events);
                }
                if let Some(Value::Array(parts)) =
                    delta.get("content").filter(|_| self.allow_images)
                {
                    self.content_parts(parts, &mut events)?;
                } else if let Some(text) = opt_str(delta, "content")? {
                    self.push_content(BlockKind::Text, text, &mut events);
                }
                if let Some(text) = opt_str(delta, "refusal")? {
                    if !text.is_empty() {
                        self.refusal = true;
                        self.push_content(BlockKind::Text, text, &mut events);
                    }
                }
                if self.allow_images {
                    if let Some(images) = delta.get("images") {
                        if !images.is_null() {
                            self.images(as_array(images, "images")?, &mut events)?;
                        }
                    }
                }
                if let Some(raw_calls) = delta.get("tool_calls") {
                    if !raw_calls.is_null() || !self.tolerant {
                        events.extend(self.tool_calls(raw_calls)?);
                    }
                }
            }
        }
        if let Some(reason) = opt_str(choice, "finish_reason")? {
            if !reason.is_empty() {
                if self.finished {
                    return Err(AdapterError::new(
                        "openai-chat stream repeated its finish reason",
                    ));
                }
                let has_calls = !self.open_tools.is_empty();
                let mut finish = if self.tolerant {
                    chat_finish(reason, has_calls)
                } else {
                    chat_finish_strict(reason)?
                };
                if self.tolerant && finish == Finish::ToolCalls && !has_calls {
                    // A known tool completion without a usable call would leave
                    // the client waiting for a tool that was skipped.
                    finish = Finish::Stop;
                }
                if self.refusal && finish == Finish::Stop {
                    finish = Finish::Refusal;
                }
                self.finished = true;
                // Chat has no per-tool end. The genuine finish reason is the
                // only point where held blocks may be promoted; [DONE] alone
                // is the success terminal and must not invent an end.
                self.end_open_blocks(&mut events);
                if self.tolerant {
                    self.tolerance.check("openai-chat")?;
                }
                events.push(Event::Finish {
                    finish,
                    stop_sequence: None,
                    input_transformations: Vec::new(),
                });
            }
        }
        Ok(events)
    }

    fn tool_calls(&mut self, value: &Value) -> Result<Vec<Event>, AdapterError> {
        let calls = as_array(value, "tool_calls")?;
        let mut events = Vec::new();
        for (position, raw) in calls.iter().enumerate() {
            let call = as_object(raw, "tool call delta")?;
            let source_index = match call.get("index") {
                None | Some(Value::Null) => position,
                Some(_) => opt_u64(call, "index")?
                    .and_then(|v| usize::try_from(v).ok())
                    .ok_or_else(|| AdapterError::new("tool call index is not a valid integer"))?,
            };
            let id = opt_str(call, "id")?.unwrap_or("");
            let mut name = "";
            let mut args = "";
            if let Some(raw_function) = call.get("function") {
                if !raw_function.is_null() || !self.tolerant {
                    let function = as_object(raw_function, "tool call function")?;
                    name = opt_str(function, "name")?.unwrap_or("");
                    args = opt_str(function, "arguments")?.unwrap_or("");
                }
            }
            let known = self.tools.get(&source_index).cloned();
            let new_call = match &known {
                None => true,
                Some(tool) => !id.is_empty() && id != tool.id,
            };
            if known.as_ref().is_some_and(|tool| tool.skipped) && !new_call {
                // A later fragment of an already-skipped tool variant never
                // becomes a tool start, content or a finish decision.
                continue;
            }
            if new_call {
                let kind_ok = match opt_str(call, "type")? {
                    None | Some("function") => true,
                    Some(_) => false,
                };
                if !kind_ok {
                    if !self.tolerant {
                        return Err(AdapterError::new(
                            "openai-chat stream carries a non-function tool call",
                        ));
                    }
                    self.tolerance.skip(AdapterSchema::ChatToolType);
                    self.tools.insert(
                        source_index,
                        ChatTool {
                            id: id.to_string(),
                            ordinal: 0,
                            block: BlockId(0),
                            skipped: true,
                        },
                    );
                    continue;
                }
                if name.is_empty() {
                    if !self.tolerant {
                        return Err(AdapterError::new(
                            "openai-chat tool call started without a name",
                        ));
                    }
                    self.tolerance.skip(AdapterSchema::ChatToolName);
                    self.tools.insert(
                        source_index,
                        ChatTool {
                            id: id.to_string(),
                            ordinal: 0,
                            block: BlockId(0),
                            skipped: true,
                        },
                    );
                    continue;
                }
                self.tolerance.usable();
                self.end_content(&mut events);
                let stable_id = if id.is_empty() {
                    self.next_generated_id += 1;
                    format!("call_{}", self.next_generated_id)
                } else {
                    id.to_string()
                };
                let ordinal = self.next_tool;
                self.next_tool += 1;
                let block = self.allocate_block();
                self.open_tools.insert(block);
                self.tools.insert(
                    source_index,
                    ChatTool {
                        id: stable_id.clone(),
                        ordinal,
                        block,
                        skipped: false,
                    },
                );
                events.push(Event::ToolStart {
                    block,
                    index: ordinal,
                    id: stable_id,
                    name: name.to_string(),
                    signature: None,
                });
            }
            let tool = self
                .tools
                .get(&source_index)
                .cloned()
                .ok_or_else(|| AdapterError::new("tool call state disappeared"))?;
            if tool.skipped {
                continue;
            }
            if !args.is_empty() {
                events.push(Event::ToolArgs {
                    block: tool.block,
                    index: tool.ordinal,
                    text: args.to_string(),
                });
            }
        }
        Ok(events)
    }

    fn done(&mut self) -> Result<Vec<Event>, AdapterError> {
        if !self.started {
            return Err(AdapterError::new(
                "openai-chat stream ended without a start frame",
            ));
        }
        if !self.finished {
            return Err(AdapterError::new(
                "openai-chat stream ended without a finish reason",
            ));
        }
        Ok(Vec::new())
    }
}

#[derive(Default)]
pub(crate) struct MessagesDecoder {
    started: bool,
    finished: bool,
    open: Option<OpenBlock>,
    next_index: usize,
    next_tool: usize,
    tolerance: Tolerance,
    tolerant: bool,
}

struct OpenBlock {
    index: usize,
    kind: MessagesBlockKind,
    tool_ordinal: Option<usize>,
}

impl OpenBlock {
    fn block_id(&self) -> BlockId {
        BlockId(self.index as u64)
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum MessagesBlockKind {
    Text,
    Thinking,
    Tool,
    /// A recognized block position whose content variant is unknown. Its
    /// deltas and stop remain accepted so later blocks keep their indices, but
    /// it produces no event.
    Skipped,
}

impl MessagesDecoder {
    fn with_tolerance(tolerant: bool) -> Self {
        Self {
            tolerant,
            ..Self::default()
        }
    }

    fn decode(
        &mut self,
        event: Option<&str>,
        value: &Value,
    ) -> Result<(EventList, bool), AdapterError> {
        let object = as_object(value, "anthropic-messages stream frame")?;
        let kind = req_str(object, "type")?;
        if let Some(name) = event {
            if name != kind {
                return Err(AdapterError::new(
                    "anthropic-messages event name does not match its data type",
                ));
            }
        }
        if kind == "ping" {
            return Ok((EventList::none(), false));
        }
        if kind == "error" {
            return Err(AdapterError::upstream_failed(
                "upstream reported an anthropic-messages stream error",
            ));
        }
        if !self.started {
            if kind == "message_start" {
                return self
                    .start(object)
                    .map(|events| (EventList::many(events), false));
            }
            if self.tolerant && !messages_known_kind(kind) {
                // Extension-only event: it carries no content or completion.
                return Ok((EventList::none(), false));
            }
            return Err(AdapterError::new(
                "anthropic-messages stream did not begin with message_start",
            ));
        }
        if kind == "content_block_delta" {
            if let Some(event) = self.fast_text_delta(object) {
                return Ok((event, false));
            }
        }
        match kind {
            "message_start" => Err(AdapterError::new(
                "anthropic-messages stream repeated message_start",
            )),
            "content_block_start" => self
                .block_start(object)
                .map(|events| (EventList::many(events), false)),
            "content_block_delta" => self
                .block_delta(object)
                .map(|events| (EventList::many(events), false)),
            "content_block_stop" => self
                .block_stop(object)
                .map(|events| (EventList::many(events), false)),
            "message_delta" => self
                .message_delta(object)
                .map(|events| (EventList::many(events), false)),
            "message_stop" => {
                if self.open.is_some() {
                    return Err(AdapterError::new(
                        "anthropic-messages message_stop arrived inside an open block",
                    ));
                }
                if !self.finished {
                    return Err(AdapterError::new(
                        "anthropic-messages message_stop arrived before a stop reason",
                    ));
                }
                Ok((EventList::none(), true))
            }
            _ => {
                if self.tolerant {
                    // An unknown named event before the stop reason is an
                    // extension-only frame: no content and no completion.
                    Ok((EventList::none(), false))
                } else {
                    Err(AdapterError::new(
                        "anthropic-messages stream event type is not supported",
                    ))
                }
            }
        }
    }

    /// One non-empty text delta in the already-open text block. Any other
    /// delta kind, shape or type is handled by `block_delta`, which repeats
    /// the full validation and error vocabulary.
    fn fast_text_delta(&mut self, event: &Map<String, Value>) -> Option<EventList> {
        let index = event.get("index")?.as_u64()?;
        let open = self.open.as_ref()?;
        if open.index != usize::try_from(index).ok()? || open.kind != MessagesBlockKind::Text {
            return None;
        }
        let delta = event.get("delta")?.as_object()?;
        if delta.get("type")?.as_str()? != "text_delta" {
            return None;
        }
        let text = delta.get("text")?.as_str()?;
        if text.is_empty() {
            return Some(EventList::none());
        }
        let block = open.block_id();
        let text = text.to_string();
        self.tolerance.usable();
        Some(EventList::one(Event::Text {
            block,
            text,
            signature: None,
        }))
    }

    fn start(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        self.started = true;
        let mut events = vec![Event::Start];
        if let Some(usage) = parse_messages_usage(event)? {
            events.push(Event::Usage(usage));
        }
        Ok(events)
    }

    fn block_index(&self, event: &Map<String, Value>) -> Result<usize, AdapterError> {
        let index = opt_u64(event, "index")?
            .and_then(|v| usize::try_from(v).ok())
            .ok_or_else(|| AdapterError::new("content block index is not a valid integer"))?;
        Ok(index)
    }

    fn block_start(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        if self.finished {
            return Err(AdapterError::new(
                "anthropic-messages content followed message_delta",
            ));
        }
        if self.open.is_some() {
            return Err(AdapterError::new(
                "anthropic-messages opened a content block before closing the previous one",
            ));
        }
        let index = self.block_index(event)?;
        if index != self.next_index {
            return Err(AdapterError::new(
                "anthropic-messages content blocks are not contiguous",
            ));
        }
        let block = as_object(
            event.get("content_block").ok_or_else(|| {
                AdapterError::new("content_block_start is missing its content_block")
            })?,
            "content block",
        )?;
        let kind = req_str(block, "type")?;
        let block_id = BlockId(index as u64);
        let mut events = Vec::new();
        match kind {
            "text" => {
                self.open = Some(OpenBlock {
                    index,
                    kind: MessagesBlockKind::Text,
                    tool_ordinal: None,
                });
                events.push(Event::BlockStart {
                    block: block_id,
                    kind: BlockKind::Text,
                });
                if let Some(text) = opt_str(block, "text")? {
                    if !text.is_empty() {
                        self.tolerance.usable();
                        events.push(Event::Text {
                            block: block_id,
                            text: text.to_string(),
                            signature: None,
                        });
                    }
                }
            }
            "thinking" => {
                self.open = Some(OpenBlock {
                    index,
                    kind: MessagesBlockKind::Thinking,
                    tool_ordinal: None,
                });
                events.push(Event::BlockStart {
                    block: block_id,
                    kind: BlockKind::Thinking,
                });
                if let Some(text) = opt_str(block, "thinking")? {
                    if !text.is_empty() {
                        self.tolerance.usable();
                        events.push(Event::Thinking {
                            block: block_id,
                            text: text.to_string(),
                        });
                    }
                }
                if let Some(signature) = opt_str(block, "signature")? {
                    if !signature.is_empty() {
                        self.tolerance.usable();
                        events.push(Event::Signature {
                            block: block_id,
                            signature: signature.to_string(),
                        });
                    }
                }
            }
            "redacted_thinking" => {
                self.open = Some(OpenBlock {
                    index,
                    kind: MessagesBlockKind::Thinking,
                    tool_ordinal: None,
                });
                let data = req_str(block, "data")?;
                if data.is_empty() {
                    return Err(AdapterError::new(
                        "anthropic-messages redacted_thinking data is empty",
                    ));
                }
                self.tolerance.usable();
                events.push(Event::BlockStart {
                    block: block_id,
                    kind: BlockKind::Thinking,
                });
                events.push(Event::Opaque {
                    block: block_id,
                    data: data.to_string(),
                });
            }
            "tool_use" => {
                let id = if self.tolerant {
                    opt_str(block, "id")?.unwrap_or("")
                } else {
                    req_str(block, "id")?
                };
                let name = if self.tolerant {
                    opt_str(block, "name")?.unwrap_or("")
                } else {
                    req_str(block, "name")?
                };
                if let Some(input) = block.get("input") {
                    if !input.is_null() || !self.tolerant {
                        let input = as_object(input, "tool_use input")?;
                        if !input.is_empty() {
                            return Err(AdapterError::new(
                                "anthropic-messages tool_use started with complete input",
                            ));
                        }
                    }
                }
                if name.is_empty() && self.tolerant {
                    // Without a name this is not a usable tool call. Keep the
                    // block position so later blocks and the stop stay valid,
                    // but do not invent a tool.
                    self.tolerance.skip(AdapterSchema::MessagesToolName);
                    self.open = Some(OpenBlock {
                        index,
                        kind: MessagesBlockKind::Skipped,
                        tool_ordinal: None,
                    });
                    return Ok(events);
                }
                self.tolerance.usable();
                let ordinal = self.next_tool;
                self.next_tool += 1;
                self.open = Some(OpenBlock {
                    index,
                    kind: MessagesBlockKind::Tool,
                    tool_ordinal: Some(ordinal),
                });
                events.push(Event::ToolStart {
                    block: block_id,
                    index: ordinal,
                    id: if id.is_empty() {
                        format!("toolu_{ordinal}")
                    } else {
                        id.to_string()
                    },
                    name: name.to_string(),
                    signature: None,
                });
            }
            _ => {
                if !skippable_messages_block(kind, self.tolerant) {
                    return Err(AdapterError::new(
                        "anthropic-messages content block type is not supported",
                    ));
                }
                self.tolerance.skip(AdapterSchema::MessagesBlockType);
                self.open = Some(OpenBlock {
                    index,
                    kind: MessagesBlockKind::Skipped,
                    tool_ordinal: None,
                });
            }
        }
        Ok(events)
    }

    fn block_delta(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        let index = self.block_index(event)?;
        let open = self.open.as_ref().ok_or_else(|| {
            AdapterError::new("anthropic-messages delta arrived without an open block")
        })?;
        if open.index != index {
            return Err(AdapterError::new(
                "anthropic-messages delta targets a block that is not open",
            ));
        }
        if open.kind == MessagesBlockKind::Skipped {
            return Ok(Vec::new());
        }
        let delta = as_object(
            event
                .get("delta")
                .ok_or_else(|| AdapterError::new("content_block_delta is missing its delta"))?,
            "content block delta",
        )?;
        let kind = req_str(delta, "type")?;
        match kind {
            "text_delta" => {
                require_kind(open, MessagesBlockKind::Text)?;
                let text = opt_str(delta, "text")?.unwrap_or("");
                if text.is_empty() {
                    Ok(Vec::new())
                } else {
                    self.tolerance.usable();
                    Ok(vec![Event::Text {
                        block: open.block_id(),
                        text: text.to_string(),
                        signature: None,
                    }])
                }
            }
            "thinking_delta" => {
                require_kind(open, MessagesBlockKind::Thinking)?;
                let text = opt_str(delta, "thinking")?.unwrap_or("");
                if text.is_empty() {
                    Ok(Vec::new())
                } else {
                    self.tolerance.usable();
                    Ok(vec![Event::Thinking {
                        block: open.block_id(),
                        text: text.to_string(),
                    }])
                }
            }
            "signature_delta" => {
                require_kind(open, MessagesBlockKind::Thinking)?;
                let signature = req_str(delta, "signature")?;
                self.tolerance.usable();
                Ok(vec![Event::Signature {
                    block: open.block_id(),
                    signature: signature.to_string(),
                }])
            }
            "input_json_delta" => {
                require_kind(open, MessagesBlockKind::Tool)?;
                let ordinal = open.tool_ordinal.ok_or_else(|| {
                    AdapterError::new("anthropic-messages tool block lost its tool identity")
                })?;
                let text = opt_str(delta, "partial_json")?.unwrap_or("");
                if text.is_empty() {
                    Ok(Vec::new())
                } else {
                    Ok(vec![Event::ToolArgs {
                        block: open.block_id(),
                        index: ordinal,
                        text: text.to_string(),
                    }])
                }
            }
            "citations_delta" => {
                if self.tolerant {
                    self.tolerance.skip(AdapterSchema::MessagesDeltaType);
                    Ok(Vec::new())
                } else {
                    Err(AdapterError::new(
                        "anthropic-messages citations cannot be converted",
                    ))
                }
            }
            _ => {
                if self.tolerant {
                    // Unknown delta variants carry content this conversion
                    // cannot represent; skip the variant and keep the block's
                    // usable siblings.
                    self.tolerance.skip(AdapterSchema::MessagesDeltaType);
                    Ok(Vec::new())
                } else {
                    Err(AdapterError::new(
                        "anthropic-messages delta type is not supported",
                    ))
                }
            }
        }
    }

    fn block_stop(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        let index = self.block_index(event)?;
        let open = self.open.as_ref().ok_or_else(|| {
            AdapterError::new("anthropic-messages closed a block that was not open")
        })?;
        if open.index != index {
            return Err(AdapterError::new(
                "anthropic-messages content block closed out of order",
            ));
        }
        let block = open.block_id();
        let skipped = open.kind == MessagesBlockKind::Skipped;
        self.open = None;
        self.next_index += 1;
        if skipped {
            Ok(Vec::new())
        } else {
            Ok(vec![Event::BlockEnd { block }])
        }
    }

    fn message_delta(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        if self.open.is_some() {
            return Err(AdapterError::new(
                "anthropic-messages message_delta arrived inside a content block",
            ));
        }
        let mut events = Vec::new();
        if let Some(usage) = parse_messages_delta_usage(event)? {
            events.push(Event::Usage(usage));
        }
        if let Some(raw_delta) = event.get("delta") {
            if !raw_delta.is_null() {
                let delta = as_object(raw_delta, "message_delta delta")?;
                let reason = opt_str(delta, "stop_reason")?.unwrap_or("");
                let stop_sequence = opt_str(delta, "stop_sequence")?.map(str::to_string);
                if !reason.is_empty() {
                    if self.finished {
                        return Err(AdapterError::new(
                            "anthropic-messages stream repeated its stop reason",
                        ));
                    }
                    self.finished = true;
                    let finish = if self.tolerant {
                        messages_finish(reason, self.next_tool > 0)
                    } else {
                        messages_finish_strict(reason)?
                    };
                    if self.tolerant {
                        self.tolerance.check("anthropic-messages")?;
                    }
                    events.push(Event::Finish {
                        finish,
                        stop_sequence,
                        input_transformations: Vec::new(),
                    });
                }
            }
        }
        Ok(events)
    }
}

/// Whether the event type is one this converter knows and therefore cannot
/// skip as an extension-only frame.
fn messages_known_kind(kind: &str) -> bool {
    matches!(
        kind,
        "message_start"
            | "ping"
            | "error"
            | "content_block_start"
            | "content_block_delta"
            | "content_block_stop"
            | "message_delta"
            | "message_stop"
    )
}

fn require_kind(open: &OpenBlock, expected: MessagesBlockKind) -> Result<(), AdapterError> {
    if open.kind == expected {
        Ok(())
    } else {
        Err(AdapterError::new(
            "anthropic-messages delta type does not match its content block",
        ))
    }
}

#[derive(Default)]
pub(crate) struct ResponsesDecoder {
    started: bool,
    finished: bool,
    refusal: bool,
    /// Cross-wire tolerance. The same decoder also validates a native
    /// Responses stream for the same-wire relay; that caller keeps every
    /// strict gate, so liberal skipping is enabled only by the cross-wire
    /// constructor.
    liberal: bool,
    /// The private same-wire bypass validates a native stream only to relay
    /// its exact bytes. It removes `input_transformations` before forwarding
    /// them, so the diagnostic's own shape is not this decoder's to police.
    bypass_diagnostics: bool,
    next_tool: usize,
    next_generated: usize,
    next_block: u64,
    /// Responses item id -> stable internal tool ordinal.
    tools: BTreeMap<String, usize>,
    /// Boxed for the same reason as the target message map: one item carries
    /// two inline retained-text prefixes, and inlining them into the map node
    /// would move the lifecycle node to a larger allocation class.
    items: BTreeMap<String, Box<ResponsesItem>>,
    retained: Retained,
    tolerance: Tolerance,
}

impl ResponsesDecoder {
    pub(crate) fn new() -> Self {
        Self::with_tolerance(false)
    }

    pub(crate) fn with_tolerance(tolerant: bool) -> Self {
        Self {
            liberal: tolerant,
            retained: Retained::with_limit(MAX_RESPONSES_DECODER_BYTES),
            ..Self::default()
        }
    }

    pub(crate) fn validate_native(
        &mut self,
        event: &str,
        value: &Value,
    ) -> Result<bool, AdapterError> {
        let prior = self.bypass_diagnostics;
        let prior_liberal = self.liberal;
        self.bypass_diagnostics = true;
        self.liberal = false;
        let result = self.decode(Some(event), value);
        self.bypass_diagnostics = prior;
        self.liberal = prior_liberal;
        result.map(|(_, terminal)| terminal)
    }
}

#[derive(Default)]
struct ResponsesItem {
    block: Option<BlockId>,
    block_kind: Option<BlockKind>,
    block_ended: bool,
    text: RetainedText,
    text_seen: bool,
    text_refusal: Option<bool>,
    /// The assistant-message phase last observed for this item. An absent
    /// member keeps `present == false`; an explicit null is preserved.
    phase: ResponsePhase,
    thinking: RetainedText,
    thinking_seen: bool,
    thinking_channel: Option<bool>,
    /// Function arguments are validated without retaining a second copy: a
    /// 1 MiB decoder cap must not mask a larger, separately budgeted waiting
    /// window. Length plus two independent incremental digests detect a final
    /// snapshot that disagrees with the deltas.
    args_digest: ArgsDigest,
    args_seen: bool,
    opaque_seen: bool,
    /// An unknown item variant was skipped. Deltas and closures for this id
    /// stay skipped instead of becoming a different item.
    skipped: bool,
    /// Content-part indexes whose source variant was skipped. Text and refusal
    /// fragments at the same item and part are not answer content and stay
    /// suppressed even though they use a known delta event type.
    skipped_parts: BTreeSet<u64>,
}

#[derive(Clone, Debug)]
struct ArgsDigest {
    first: u64,
    second: u64,
    len: usize,
}

impl Default for ArgsDigest {
    fn default() -> Self {
        Self {
            first: 0xcbf2_9ce4_8422_2325,
            second: 0x9e37_79b9_7f4a_7c15,
            len: 0,
        }
    }
}

impl ArgsDigest {
    fn update(&mut self, bytes: &[u8]) {
        for &byte in bytes {
            self.first = (self.first ^ u64::from(byte)).wrapping_mul(0x0000_0100_0000_01b3);
            self.second = (self.second ^ u64::from(byte)).wrapping_mul(0x9e37_79b1_85eb_ca87);
        }
        self.len = self.len.saturating_add(bytes.len());
    }

    fn matches(&self, bytes: &[u8]) -> bool {
        let mut other = Self::default();
        other.update(bytes);
        other.len == self.len && other.first == self.first && other.second == self.second
    }
}

impl ResponsesDecoder {
    fn allocate_block(&mut self) -> BlockId {
        let block = BlockId(self.next_block);
        self.next_block += 1;
        block
    }

    fn ensure_block(&mut self, id: &str, kind: BlockKind) -> Result<BlockId, AdapterError> {
        let existing = self.items.get(id).and_then(|item| item.block);
        let block = match existing {
            Some(block) => block,
            None => {
                let block = self.allocate_block();
                self.item(id)?.block = Some(block);
                block
            }
        };
        let item = self.item(id)?;
        if item.block_kind.is_some_and(|open| open != kind) {
            return Err(AdapterError::new(
                "openai-responses item changed its content channel",
            ));
        }
        item.block_kind = Some(kind);
        Ok(block)
    }

    fn end_block(&mut self, id: &str) -> Option<BlockId> {
        let item = self.items.get_mut(id)?;
        if item.block_ended {
            return None;
        }
        let block = item.block?;
        item.block_ended = true;
        Some(block)
    }

    fn decode(
        &mut self,
        event: Option<&str>,
        value: &Value,
    ) -> Result<(EventList, bool), AdapterError> {
        let object = as_object(value, "openai-responses stream event")?;
        let kind = req_str(object, "type")?;
        if let Some(name) = event {
            if name != kind {
                return Err(AdapterError::new(
                    "openai-responses event name does not match its data type",
                ));
            }
        }
        if !self.started {
            if kind != "response.created" && kind != "response.in_progress" {
                if self.liberal && !responses_known_kind(kind) {
                    // Extension-only frame: it carries no content, usage or
                    // completion, and the stream still starts at its genuine
                    // response.created/in_progress.
                    return Ok((EventList::none(), false));
                }
                return Err(AdapterError::new(
                    "openai-responses stream did not begin with response.created",
                ));
            }
            self.started = true;
            return Ok((EventList::one(Event::Start), false));
        }
        match kind {
            "response.created" | "response.in_progress" => Ok((EventList::none(), false)),
            "response.output_item.added" => {
                self.item_added(object).map(|e| (EventList::many(e), false))
            }
            "response.content_part.added" | "response.content_part.done" => {
                if !check_responses_part(object, kind, self.liberal)? {
                    self.mark_skipped_part(
                        req_str(object, "item_id")?,
                        responses_content_index(object)?,
                    )?;
                    self.tolerance.skip(AdapterSchema::ResponsesPartType);
                }
                Ok((EventList::none(), false))
            }
            "response.output_text.delta" => self
                .text_delta(object, false)
                .map(|e| (EventList::optional(e), false)),
            "response.refusal.delta" => self
                .text_delta(object, true)
                .map(|e| (EventList::optional(e), false)),
            "response.output_text.done" => self
                .text_done(object, false)
                .map(|e| (EventList::optional(e), false)),
            "response.refusal.done" => self
                .text_done(object, true)
                .map(|e| (EventList::optional(e), false)),
            "response.reasoning_summary_text.delta" | "response.reasoning_text.delta" => self
                .thinking_delta(object, kind == "response.reasoning_text.delta")
                .map(|e| (EventList::optional(e), false)),
            "response.reasoning_summary_text.done" | "response.reasoning_text.done" => self
                .thinking_done(object, kind == "response.reasoning_text.done")
                .map(|e| (EventList::optional(e), false)),
            "response.reasoning_summary_part.added" | "response.reasoning_summary_part.done" => {
                if !check_responses_reasoning_part(object, self.liberal)? {
                    self.tolerance.skip(AdapterSchema::ResponsesReasoningType);
                }
                Ok((EventList::none(), false))
            }
            "response.function_call_arguments.delta" => {
                self.args_delta(object).map(|e| (EventList::many(e), false))
            }
            "response.function_call_arguments.done" => {
                self.args_done(object).map(|e| (EventList::many(e), false))
            }
            "response.output_item.done" => {
                self.item_done(object).map(|e| (EventList::many(e), false))
            }
            "response.completed" | "response.incomplete" => self
                .terminal(object, kind)
                .map(|(events, terminal)| (EventList::many(events), terminal)),
            "response.failed" => Err(AdapterError::upstream_failed(
                "upstream reported a failed openai-responses stream",
            )),
            "error" => Err(AdapterError::upstream_failed(
                "upstream reported an openai-responses stream error",
            )),
            "response.output_text.annotation.added" => {
                if self.liberal {
                    // Citation metadata is not answer content and has no
                    // cross-wire representation; skip it, keep the text.
                    Ok((EventList::none(), false))
                } else {
                    Err(AdapterError::new(
                        "openai-responses citations cannot be converted",
                    ))
                }
            }
            _ => {
                if self.liberal {
                    // Extension-only frame: no content, usage or completion.
                    Ok((EventList::none(), false))
                } else {
                    Err(AdapterError::new(
                        "openai-responses stream event type is not supported",
                    ))
                }
            }
        }
    }

    fn item(&mut self, id: &str) -> Result<&mut ResponsesItem, AdapterError> {
        if !self.items.contains_key(id) {
            self.retained.reserve_item(id)?;
            self.items
                .insert(id.to_string(), Box::new(ResponsesItem::default()));
        }
        self.items
            .get_mut(id)
            .map(|item| &mut **item)
            .ok_or_else(|| AdapterError::new("responses item state disappeared"))
    }

    fn reserve(&mut self, bytes: usize) -> Result<(), AdapterError> {
        self.retained.reserve(bytes)
    }

    fn skipped_item(&self, id: &str) -> bool {
        self.items.get(id).is_some_and(|item| item.skipped)
    }

    fn skipped_part(&self, id: &str, index: u64) -> bool {
        self.items
            .get(id)
            .is_some_and(|item| item.skipped_parts.contains(&index))
    }

    /// Remember one skipped content-part position. Its later text/refusal
    /// fragments must not become answer content. The marker is charged to the
    /// decoder's existing retained-state budget and capped per item.
    fn mark_skipped_part(&mut self, id: &str, index: u64) -> Result<(), AdapterError> {
        if self.skipped_part(id, index) {
            return Ok(());
        }
        if self
            .items
            .get(id)
            .is_some_and(|item| item.skipped_parts.len() >= MAX_SKIPPED_CONTENT_PARTS)
        {
            return Err(AdapterError::new(
                "openai-responses skipped too many content parts",
            ));
        }
        self.reserve(RETAINED_ITEM_OVERHEAD)?;
        self.item(id)?.skipped_parts.insert(index);
        Ok(())
    }

    /// Record a message item's phase tri-state. An absent member is not a
    /// change and keeps the prior value. A first observation or a change is
    /// returned as an event so the target can replay it on the same item.
    fn remember_phase(&mut self, item: &Map<String, Value>) -> Result<Option<Event>, AdapterError> {
        let id = req_str(item, "id")?;
        let phase = responses_message_phase(item)?;
        if !phase.present {
            return Ok(None);
        }
        let block = self.ensure_block(id, BlockKind::Text)?;
        let (same, prior) = {
            let state = self.item(id)?;
            (state.phase == phase, state.phase.value.len())
        };
        if same {
            return Ok(None);
        }
        self.reserve(phase.value.len().saturating_sub(prior))?;
        self.item(id)?.phase = phase.clone();
        Ok(Some(Event::Phase { block, phase }))
    }

    fn item_added(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        let item = as_object(
            event
                .get("item")
                .ok_or_else(|| AdapterError::new("output_item.added is missing its item"))?,
            "output item",
        )?;
        let kind = req_str(item, "type")?;
        match kind {
            "message" => {
                let id = req_str(item, "id")?;
                let block = self.ensure_block(id, BlockKind::Text)?;
                if let Some(raw) = item.get("content") {
                    if !raw.is_null() || !self.liberal {
                        let content = as_array(raw, "message content")?;
                        for (index, part) in content.iter().enumerate() {
                            let part = as_object(part, "message content part")?;
                            let part_kind = req_str(part, "type")?;
                            if part_kind != "output_text" && part_kind != "refusal" {
                                if self.liberal {
                                    self.mark_skipped_part(id, index as u64)?;
                                    self.tolerance.skip(AdapterSchema::ResponsesPartType);
                                    continue;
                                }
                                return Err(AdapterError::new(
                                    "openai-responses output content cannot be converted",
                                ));
                            }
                            let text_key = if part_kind == "refusal" {
                                "refusal"
                            } else {
                                "text"
                            };
                            if opt_str(part, text_key)?.is_some_and(|s| !s.is_empty()) {
                                return Err(AdapterError::new(
                                    "openai-responses output message started with text",
                                ));
                            }
                        }
                    }
                }
                let mut events = Vec::new();
                if let Some(phase) = self.remember_phase(item)? {
                    events.push(phase);
                }
                events.push(Event::BlockStart {
                    block,
                    kind: BlockKind::Text,
                });
                Ok(events)
            }
            "function_call" => {
                let item_id = req_str(item, "id")?;
                let call_id = if self.liberal {
                    opt_str(item, "call_id")?.unwrap_or("")
                } else {
                    req_str(item, "call_id")?
                };
                let name = if self.liberal {
                    opt_str(item, "name")?.unwrap_or("")
                } else {
                    req_str(item, "name")?
                };
                let namespace = opt_str(item, "namespace")?;
                if opt_str(item, "arguments")?.is_some_and(|s| !s.is_empty()) {
                    return Err(AdapterError::new(
                        "openai-responses function call started with arguments",
                    ));
                }
                if self.tools.contains_key(item_id) {
                    return Err(AdapterError::new(
                        "openai-responses tool call started twice",
                    ));
                }
                if name.is_empty() && self.liberal {
                    // Without a name there is no usable tool call. Keep the
                    // item identity so its later deltas stay skipped and
                    // later usable siblings still convert.
                    self.tolerance.skip(AdapterSchema::ResponsesToolName);
                    self.item(item_id)?.skipped = true;
                    return Ok(Vec::new());
                }
                self.tolerance.usable();
                let block = self.ensure_block(item_id, BlockKind::Tool)?;
                let ordinal = self.next_tool;
                self.next_tool += 1;
                self.tools.insert(item_id.to_string(), ordinal);
                let mut events = Vec::new();
                if let Some(namespace) = namespace {
                    events.push(Event::ToolNamespace {
                        index: ordinal,
                        namespace: namespace.to_string(),
                    });
                }
                events.push(Event::ToolStart {
                    block,
                    index: ordinal,
                    id: if call_id.is_empty() {
                        self.generated_tool_id()
                    } else {
                        call_id.to_string()
                    },
                    name: name.to_string(),
                    signature: None,
                });
                Ok(events)
            }
            "reasoning" => {
                let id = req_str(item, "id")?;
                let block = self.ensure_block(id, BlockKind::Thinking)?;
                if opt_str(item, "encrypted_content")?.is_some_and(|s| !s.is_empty()) {
                    return Err(AdapterError::new(
                        "openai-responses reasoning started with sealed content",
                    ));
                }
                for key in ["summary", "content"] {
                    if let Some(raw) = item.get(key) {
                        if raw.is_null() && self.liberal {
                            continue;
                        }
                        let parts = as_array(raw, "reasoning parts")?;
                        for part in parts {
                            let part = as_object(part, "reasoning part")?;
                            if opt_str(part, "text")?.is_some_and(|s| !s.is_empty()) {
                                return Err(AdapterError::new(
                                    "openai-responses reasoning item started with text",
                                ));
                            }
                        }
                    }
                }
                Ok(vec![Event::BlockStart {
                    block,
                    kind: BlockKind::Thinking,
                }])
            }
            _ => {
                if !skippable_responses_item(kind, self.liberal) {
                    return Err(AdapterError::new(
                        "openai-responses output item type is not supported",
                    ));
                }
                self.tolerance.skip(AdapterSchema::ResponsesItemType);
                if let Some(id) = opt_str(item, "id")? {
                    if !id.is_empty() {
                        self.item(id)?.skipped = true;
                    }
                }
                Ok(Vec::new())
            }
        }
    }

    fn text_delta(
        &mut self,
        event: &Map<String, Value>,
        refusal: bool,
    ) -> Result<Option<Event>, AdapterError> {
        let item_id = req_str(event, "item_id")?;
        if self.skipped_item(item_id) {
            return Ok(None);
        }
        if self.skipped_part(item_id, responses_content_index(event)?) {
            return Ok(None);
        }
        let delta = opt_str(event, "delta")?.unwrap_or("");
        let block = self.ensure_block(item_id, BlockKind::Text)?;
        let item = self.item(item_id)?;
        match item.text_refusal {
            Some(prior) if prior != refusal => {
                return Err(AdapterError::new(
                    "openai-responses text and refusal deltas conflict",
                ));
            }
            None => item.text_refusal = Some(refusal),
            _ => {}
        }
        if refusal {
            self.refusal = true;
        }
        if delta.is_empty() {
            return Ok(None);
        }
        self.tolerance.usable();
        self.reserve(delta.len())?;
        let item = self.item(item_id)?;
        item.text.push_str(delta);
        item.text_seen = true;
        Ok(Some(Event::Text {
            block,
            text: delta.to_string(),
            signature: None,
        }))
    }

    fn text_done(
        &mut self,
        event: &Map<String, Value>,
        refusal: bool,
    ) -> Result<Option<Event>, AdapterError> {
        let item_id = req_str(event, "item_id")?;
        if self.skipped_item(item_id) {
            return Ok(None);
        }
        if self.skipped_part(item_id, responses_content_index(event)?) {
            return Ok(None);
        }
        let key = if refusal { "refusal" } else { "text" };
        let text = opt_str(event, key)?.unwrap_or("");
        let block = self.ensure_block(item_id, BlockKind::Text)?;
        if refusal {
            self.refusal = true;
        }
        let item = self.item(item_id)?;
        match item.text_refusal {
            Some(prior) if prior != refusal => {
                return Err(AdapterError::new(
                    "openai-responses text and refusal channels conflict",
                ));
            }
            None => item.text_refusal = Some(refusal),
            _ => {}
        }
        if item.text_seen {
            if !item.text.eq_str(text) {
                return Err(AdapterError::new(
                    "openai-responses complete text does not match its deltas",
                ));
            }
            return Ok(None);
        }
        self.reserve(text.len())?;
        let item = self.item(item_id)?;
        item.text_seen = true;
        item.text.push_str(text);
        if text.is_empty() {
            Ok(None)
        } else {
            self.tolerance.usable();
            Ok(Some(Event::Text {
                block,
                text: text.to_string(),
                signature: None,
            }))
        }
    }

    fn thinking_delta(
        &mut self,
        event: &Map<String, Value>,
        content: bool,
    ) -> Result<Option<Event>, AdapterError> {
        let item_id = req_str(event, "item_id")?;
        if self.skipped_item(item_id) {
            return Ok(None);
        }
        let delta = opt_str(event, "delta")?.unwrap_or("");
        let block = self.ensure_block(item_id, BlockKind::Thinking)?;
        let item = self.item(item_id)?;
        match item.thinking_channel {
            Some(prior) if prior != content => {
                return Err(AdapterError::new(
                    "openai-responses reasoning summary and content conflict",
                ));
            }
            None => item.thinking_channel = Some(content),
            _ => {}
        }
        if delta.is_empty() {
            return Ok(None);
        }
        self.tolerance.usable();
        self.reserve(delta.len())?;
        let item = self.item(item_id)?;
        item.thinking.push_str(delta);
        item.thinking_seen = true;
        Ok(Some(Event::Thinking {
            block,
            text: delta.to_string(),
        }))
    }

    fn thinking_done(
        &mut self,
        event: &Map<String, Value>,
        content: bool,
    ) -> Result<Option<Event>, AdapterError> {
        let item_id = req_str(event, "item_id")?;
        if self.skipped_item(item_id) {
            return Ok(None);
        }
        let text = opt_str(event, "text")?.unwrap_or("");
        let block = self.ensure_block(item_id, BlockKind::Thinking)?;
        let item = self.item(item_id)?;
        match item.thinking_channel {
            Some(prior) if prior != content => {
                return Err(AdapterError::new(
                    "openai-responses reasoning channels conflict",
                ));
            }
            None => item.thinking_channel = Some(content),
            _ => {}
        }
        if item.thinking_seen {
            if !item.thinking.eq_str(text) {
                return Err(AdapterError::new(
                    "openai-responses complete reasoning does not match its deltas",
                ));
            }
            return Ok(None);
        }
        self.reserve(text.len())?;
        let item = self.item(item_id)?;
        item.thinking_seen = true;
        item.thinking.push_str(text);
        if text.is_empty() {
            Ok(None)
        } else {
            self.tolerance.usable();
            Ok(Some(Event::Thinking {
                block,
                text: text.to_string(),
            }))
        }
    }

    fn args_delta(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        let item_id = req_str(event, "item_id")?;
        if self.skipped_item(item_id) {
            return Ok(Vec::new());
        }
        let ordinal = *self.tools.get(item_id).ok_or_else(|| {
            AdapterError::new("openai-responses arguments target an unknown tool call")
        })?;
        let delta = opt_str(event, "delta")?.unwrap_or("");
        let block = self.ensure_block(item_id, BlockKind::Tool)?;
        if delta.is_empty() {
            return Ok(Vec::new());
        }
        // The complete arguments are never retained a second time here: the
        // incremental digest plus length is enough to validate the complete
        // argument snapshot later, so a 2 MiB waiting window is not masked by
        // the decoder's smaller text/reasoning retention cap.
        let item = self.item(item_id)?;
        item.args_digest.update(delta.as_bytes());
        item.args_seen = true;
        Ok(vec![Event::ToolArgs {
            block,
            index: ordinal,
            text: delta.to_string(),
        }])
    }

    fn args_done(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        let item_id = req_str(event, "item_id")?;
        if self.skipped_item(item_id) {
            return Ok(Vec::new());
        }
        let ordinal = *self.tools.get(item_id).ok_or_else(|| {
            AdapterError::new("openai-responses arguments target an unknown tool call")
        })?;
        let args = opt_str(event, "arguments")?.unwrap_or("");
        let block = self.ensure_block(item_id, BlockKind::Tool)?;
        let already_seen = self.items.get(item_id).is_some_and(|item| item.args_seen);
        if already_seen {
            let matches = self
                .items
                .get(item_id)
                .is_some_and(|item| item.args_digest.matches(args.as_bytes()));
            if !matches {
                return Err(AdapterError::new(
                    "openai-responses complete arguments do not match their deltas",
                ));
            }
        } else {
            let item = self.item(item_id)?;
            item.args_digest.update(args.as_bytes());
            item.args_seen = true;
        }
        let mut events = Vec::new();
        if !already_seen && !args.is_empty() {
            events.push(Event::ToolArgs {
                block,
                index: ordinal,
                text: args.to_string(),
            });
        }
        // `function_call_arguments.done` is a validated closure even though
        // `output_item.done` follows later. The latter validates the same
        // snapshot and must not emit a second end.
        if let Some(block) = self.end_block(item_id) {
            events.push(Event::BlockEnd { block });
        }
        Ok(events)
    }

    fn item_done(&mut self, event: &Map<String, Value>) -> Result<Vec<Event>, AdapterError> {
        let item = as_object(
            event
                .get("item")
                .ok_or_else(|| AdapterError::new("output_item.done is missing its item"))?,
            "output item",
        )?;
        let id = req_str(item, "id")?;
        if self.skipped_item(id) {
            return Ok(Vec::new());
        }
        let mut events = self.process_final_item(item)?;
        if let Some(block) = self.end_block(id) {
            events.push(Event::BlockEnd { block });
        }
        Ok(events)
    }

    fn process_final_item(
        &mut self,
        item: &Map<String, Value>,
    ) -> Result<Vec<Event>, AdapterError> {
        if let Some(id) = opt_str(item, "id")? {
            if self.skipped_item(id) {
                return Ok(Vec::new());
            }
        }
        let kind = req_str(item, "type")?;
        let mut events = Vec::new();
        match kind {
            "message" => {
                let id = req_str(item, "id")?;
                let block = self.ensure_block(id, BlockKind::Text)?;
                // A final snapshot may carry a phase the deltas did not. It is
                // applied to the same item before any text is validated.
                if let Some(phase) = self.remember_phase(item)? {
                    events.push(phase);
                }
                let Some(raw_content) = item.get("content") else {
                    return Ok(events);
                };
                if raw_content.is_null() && self.liberal {
                    return Ok(events);
                }
                let content = as_array(raw_content, "message content")?;
                for raw_part in content {
                    let part = as_object(raw_part, "message content part")?;
                    let part_kind = req_str(part, "type")?;
                    let refusal = match part_kind {
                        "output_text" => false,
                        "refusal" => true,
                        _ => {
                            if self.liberal {
                                self.tolerance.skip(AdapterSchema::ResponsesPartType);
                                continue;
                            }
                            return Err(AdapterError::new(
                                "openai-responses output content cannot be converted",
                            ));
                        }
                    };
                    check_responses_text_part(part, part_kind, self.liberal)?;
                    let key = if refusal { "refusal" } else { "text" };
                    let text = opt_str(part, key)?.unwrap_or("");
                    if let Some(state) = self.items.get(id) {
                        if state.text_seen {
                            if !state.text.eq_str(text) {
                                return Err(AdapterError::new(
                                    "openai-responses final content does not match its deltas",
                                ));
                            }
                            continue;
                        }
                    }
                    self.reserve(text.len())?;
                    if refusal {
                        self.refusal = true;
                    }
                    let state = self.item(id)?;
                    state.text_seen = true;
                    state.text.push_str(text);
                    if refusal {
                        state.text_refusal = Some(true);
                    }
                    if !text.is_empty() {
                        self.tolerance.usable();
                        events.push(Event::Text {
                            block,
                            text: text.to_string(),
                            signature: None,
                        });
                    }
                }
            }
            "function_call" => {
                let item_id = req_str(item, "id")?;
                let call_id = if self.liberal {
                    opt_str(item, "call_id")?.unwrap_or("")
                } else {
                    req_str(item, "call_id")?
                };
                let name = if self.liberal {
                    opt_str(item, "name")?.unwrap_or("")
                } else {
                    req_str(item, "name")?
                };
                let namespace = opt_str(item, "namespace")?;
                let args = opt_str(item, "arguments")?.unwrap_or("");
                if name.is_empty() && self.liberal {
                    self.tolerance.skip(AdapterSchema::ResponsesToolName);
                    self.item(item_id)?.skipped = true;
                    return Ok(Vec::new());
                }
                self.tolerance.usable();
                let block = self.ensure_block(item_id, BlockKind::Tool)?;
                let ordinal = if let Some(ordinal) = self.tools.get(item_id).copied() {
                    if let Some(namespace) = namespace {
                        events.push(Event::ToolNamespace {
                            index: ordinal,
                            namespace: namespace.to_string(),
                        });
                    }
                    ordinal
                } else {
                    let ordinal = self.next_tool;
                    self.next_tool += 1;
                    self.tools.insert(item_id.to_string(), ordinal);
                    if let Some(namespace) = namespace {
                        events.push(Event::ToolNamespace {
                            index: ordinal,
                            namespace: namespace.to_string(),
                        });
                    }
                    events.push(Event::ToolStart {
                        block,
                        index: ordinal,
                        id: if call_id.is_empty() {
                            self.generated_tool_id()
                        } else {
                            call_id.to_string()
                        },
                        name: name.to_string(),
                        signature: None,
                    });
                    ordinal
                };
                let already_seen = self.items.get(item_id).is_some_and(|state| state.args_seen);
                if already_seen {
                    let matches = self
                        .items
                        .get(item_id)
                        .is_some_and(|state| state.args_digest.matches(args.as_bytes()));
                    if !matches {
                        return Err(AdapterError::new(
                            "openai-responses final arguments do not match their deltas",
                        ));
                    }
                } else {
                    let state = self.item(item_id)?;
                    state.args_seen = true;
                    state.args_digest.update(args.as_bytes());
                    if !args.is_empty() {
                        events.push(Event::ToolArgs {
                            block,
                            index: ordinal,
                            text: args.to_string(),
                        });
                    }
                }
            }
            "reasoning" => {
                let item_id = req_str(item, "id")?;
                let block = self.ensure_block(item_id, BlockKind::Thinking)?;
                let (text, opaque, skipped) = responses_reasoning_values(item, self.liberal)?;
                if skipped {
                    self.tolerance.skip(AdapterSchema::ResponsesReasoningType);
                }
                let prior = self.items.get(item_id);
                let thinking_seen = prior.is_some_and(|state| state.thinking_seen);
                let opaque_seen = prior.is_some_and(|state| state.opaque_seen);
                if thinking_seen {
                    if prior.is_some_and(|state| !state.thinking.eq_str(&text)) {
                        return Err(AdapterError::new(
                            "openai-responses final reasoning does not match its deltas",
                        ));
                    }
                } else if !text.is_empty() {
                    self.tolerance.usable();
                    self.reserve(text.len())?;
                    events.push(Event::Thinking {
                        block,
                        text: text.clone(),
                    });
                }
                if let Some(ref opaque) = opaque {
                    if !opaque_seen {
                        self.tolerance.usable();
                        self.reserve(opaque.len())?;
                        events.push(Event::Opaque {
                            block,
                            data: opaque.clone(),
                        });
                    }
                }
                let state = self.item(item_id)?;
                if !thinking_seen && !text.is_empty() {
                    state.thinking_seen = true;
                    state.thinking.push_str(&text);
                }
                if opaque.is_some() && !opaque_seen {
                    state.opaque_seen = true;
                }
            }
            _ => {
                if !skippable_responses_item(kind, self.liberal) {
                    return Err(AdapterError::new(
                        "openai-responses output item type is not supported",
                    ));
                }
                self.tolerance.skip(AdapterSchema::ResponsesItemType);
                if let Some(id) = opt_str(item, "id")? {
                    if !id.is_empty() {
                        self.item(id)?.skipped = true;
                    }
                }
                return Ok(Vec::new());
            }
        }
        Ok(events)
    }

    fn terminal(
        &mut self,
        event: &Map<String, Value>,
        kind: &str,
    ) -> Result<(Vec<Event>, bool), AdapterError> {
        let response = as_object(
            event
                .get("response")
                .ok_or_else(|| AdapterError::new("terminal event is missing its response"))?,
            "terminal response",
        )?;
        let status = if self.liberal {
            opt_str(response, "status")?
        } else {
            Some(req_str(response, "status")?)
        };
        if let Some(status) = status {
            responses_check_terminal_status(kind, status, self.liberal)?;
        }
        let mut events = Vec::new();
        if let Some(raw_output) = response.get("output") {
            if !raw_output.is_null() {
                let output = as_array(raw_output, "output")?;
                for raw_item in output {
                    let item = as_object(raw_item, "output item")?;
                    let item_kind = req_str(item, "type")?;
                    if !responses_item_known(item_kind) {
                        if !skippable_responses_item(item_kind, self.liberal) {
                            return Err(AdapterError::new(
                                "openai-responses output item type is not supported",
                            ));
                        }
                        self.tolerance.skip(AdapterSchema::ResponsesItemType);
                        if let Some(id) = opt_str(item, "id")? {
                            if !id.is_empty() {
                                self.item(id)?.skipped = true;
                            }
                        }
                        continue;
                    }
                    let id = req_str(item, "id")?;
                    events.extend(self.process_final_item(item)?);
                    if let Some(block) = self.end_block(id) {
                        events.push(Event::BlockEnd { block });
                    }
                }
            }
        }
        // The final snapshot is authoritative. Any block that streamed but was
        // not repeated in `output` is still genuinely closed by the source's
        // own terminal, in source-start order.
        let mut remaining: Vec<(BlockId, String)> = self
            .items
            .iter()
            .filter_map(|(id, item)| {
                item.block
                    .filter(|_| !item.block_ended)
                    .map(|block| (block, id.clone()))
            })
            .collect();
        remaining.sort_by_key(|(block, _)| *block);
        for (_, id) in remaining {
            if let Some(block) = self.end_block(&id) {
                events.push(Event::BlockEnd { block });
            }
        }
        let finish = responses_finish(
            response,
            status,
            !self.tools.is_empty(),
            self.refusal,
            self.liberal,
        )?;
        let input_transformations = if self.bypass_diagnostics {
            responses_input_transformations(response, self.liberal).unwrap_or_default()
        } else {
            responses_input_transformations(response, self.liberal)?
        };
        if let Some(usage) = parse_responses_usage(response)? {
            events.push(Event::Usage(usage));
        }
        self.tolerance.check("openai-responses")?;
        self.finished = true;
        events.push(Event::Finish {
            finish,
            stop_sequence: None,
            input_transformations,
        });
        Ok((events, true))
    }

    fn generated_tool_id(&mut self) -> String {
        self.next_generated += 1;
        format!("call_{}", self.next_generated)
    }
}

/// The content-part position a Responses delta belongs to. A missing index is
/// treated as the first part; a present value must be a non-negative integer.
fn responses_content_index(event: &Map<String, Value>) -> Result<u64, AdapterError> {
    Ok(opt_u64(event, "content_index")?.unwrap_or(0))
}

/// Validate one content-part add/done event. `Ok(false)` means the part type is
/// unknown and was skipped under liberal conversion; the caller records the
/// schema path.
fn check_responses_part(
    event: &Map<String, Value>,
    kind: &str,
    liberal: bool,
) -> Result<bool, AdapterError> {
    let part = as_object(
        event
            .get("part")
            .ok_or_else(|| AdapterError::new("content part event is missing its part"))?,
        "content part",
    )?;
    let part_kind = req_str(part, "type")?;
    if part_kind != "output_text" && part_kind != "refusal" {
        if liberal {
            return Ok(false);
        }
        return Err(AdapterError::new(
            "openai-responses content part type is not supported",
        ));
    }
    check_responses_text_part(part, part_kind, liberal)?;
    if kind == "response.content_part.added" {
        let key = if part_kind == "refusal" {
            "refusal"
        } else {
            "text"
        };
        if opt_str(part, key)?.is_some_and(|s| !s.is_empty()) {
            return Err(AdapterError::new(
                "openai-responses content part started with text",
            ));
        }
    }
    Ok(true)
}

fn check_responses_text_part(
    part: &Map<String, Value>,
    kind: &str,
    liberal: bool,
) -> Result<(), AdapterError> {
    match kind {
        "output_text" => {
            if let Some(raw) = part.get("annotations") {
                if !raw.is_null() || !liberal {
                    let annotations = as_array(raw, "annotations")?;
                    if !annotations.is_empty() && !liberal {
                        return Err(AdapterError::new(
                            "openai-responses citations cannot be converted",
                        ));
                    }
                }
            }
            if let Some(raw) = part.get("logprobs") {
                if !raw.is_null() {
                    let logprobs = as_array(raw, "logprobs")?;
                    if !logprobs.is_empty() && !liberal {
                        return Err(AdapterError::new(
                            "openai-responses logprobs cannot be converted",
                        ));
                    }
                }
            }
            Ok(())
        }
        "refusal" => Ok(()),
        _ => Err(AdapterError::new(
            "openai-responses content part type is not supported",
        )),
    }
}

fn check_responses_reasoning_part(
    event: &Map<String, Value>,
    liberal: bool,
) -> Result<bool, AdapterError> {
    let Some(raw_part) = event.get("part") else {
        return Ok(true);
    };
    if raw_part.is_null() && liberal {
        return Ok(true);
    }
    let part = as_object(raw_part, "reasoning summary part")?;
    if let Some(kind) = opt_str(part, "type")? {
        if kind != "summary_text" {
            if liberal {
                return Ok(false);
            }
            return Err(AdapterError::new(
                "openai-responses reasoning summary part type is not supported",
            ));
        }
    }
    Ok(true)
}

fn responses_reasoning_values(
    item: &Map<String, Value>,
    liberal: bool,
) -> Result<(String, Option<String>, bool), AdapterError> {
    let mut text = String::new();
    let mut skipped = false;
    let summary = match item.get("summary") {
        Some(value) if !value.is_null() || !liberal => Some(value),
        _ => None,
    };
    let content = match item.get("content") {
        Some(value) if !value.is_null() || !liberal => Some(value),
        _ => None,
    };
    if let Some(raw) = summary {
        for raw_part in as_array(raw, "reasoning summary")? {
            let part = as_object(raw_part, "reasoning summary part")?;
            if let Some(kind) = opt_str(part, "type")? {
                if kind != "summary_text" {
                    if liberal {
                        skipped = true;
                        continue;
                    }
                    return Err(AdapterError::new(
                        "openai-responses reasoning summary part type is not supported",
                    ));
                }
            }
            text.push_str(opt_str(part, "text")?.unwrap_or(""));
        }
    } else if let Some(raw) = content {
        for raw_part in as_array(raw, "reasoning content")? {
            let part = as_object(raw_part, "reasoning content part")?;
            if let Some(kind) = opt_str(part, "type")? {
                if kind != "reasoning_text" {
                    if liberal {
                        skipped = true;
                        continue;
                    }
                    return Err(AdapterError::new(
                        "openai-responses reasoning content type is not supported",
                    ));
                }
            }
            text.push_str(opt_str(part, "text")?.unwrap_or(""));
        }
    }
    let opaque = opt_str(item, "encrypted_content")?.map(str::to_string);
    Ok((text, opaque.filter(|s| !s.is_empty()), skipped))
}

/// Whether the event type is one this converter knows and therefore cannot
/// skip as an extension-only frame.
fn responses_known_kind(kind: &str) -> bool {
    matches!(
        kind,
        "response.created"
            | "response.in_progress"
            | "response.output_item.added"
            | "response.content_part.added"
            | "response.content_part.done"
            | "response.output_text.delta"
            | "response.refusal.delta"
            | "response.output_text.done"
            | "response.refusal.done"
            | "response.reasoning_summary_text.delta"
            | "response.reasoning_text.delta"
            | "response.reasoning_summary_text.done"
            | "response.reasoning_text.done"
            | "response.reasoning_summary_part.added"
            | "response.reasoning_summary_part.done"
            | "response.function_call_arguments.delta"
            | "response.function_call_arguments.done"
            | "response.output_item.done"
            | "response.completed"
            | "response.incomplete"
            | "response.failed"
            | "error"
            | "response.output_text.annotation.added"
    )
}

/// Whether an output item type is one this converter knows.
fn responses_item_known(kind: &str) -> bool {
    matches!(kind, "message" | "function_call" | "reasoning")
}

/// Known hosted Responses output item families. Their content is produced by
/// the provider, not by a client function, so they remain explicit refusals
/// even under cross-wire tolerance. Keep this list aligned with the request
/// decoder's `hosted_responses_item`.
fn hosted_responses_item(kind: &str) -> bool {
    matches!(
        kind,
        "web_search_call"
            | "file_search_call"
            | "computer_call"
            | "computer_call_output"
            | "code_interpreter_call"
            | "image_generation_call"
            | "mcp_call"
            | "mcp_list_tools"
            | "mcp_approval_request"
            | "mcp_approval_response"
            | "local_shell_call"
    )
}

/// Known Anthropic server-side blocks are not client conversation content and
/// stay explicit refusals. Keep this list aligned with the request decoder's
/// `server_messages_block`.
fn server_messages_block(kind: &str) -> bool {
    matches!(
        kind,
        "server_tool_use"
            | "web_search_tool_result"
            | "mcp_tool_use"
            | "mcp_tool_result"
            | "container_upload"
            | "bash_code_execution_tool_result"
            | "text_editor_code_execution_tool_result"
    )
}

/// A genuine future variant is the only unknown Responses item that may be
/// skipped. A known hosted item stays an explicit refusal.
fn skippable_responses_item(kind: &str, liberal: bool) -> bool {
    liberal && !responses_item_known(kind) && !hosted_responses_item(kind)
}

/// A genuine future variant is the only unknown Messages block that may be
/// skipped. A known server-side block stays an explicit refusal.
fn skippable_messages_block(kind: &str, tolerant: bool) -> bool {
    tolerant && !server_messages_block(kind)
}

// ---------------------------------------------------------------------------
// Gemini and Ollama source decoders
// ---------------------------------------------------------------------------

#[derive(Default)]
pub(crate) struct GeminiDecoder {
    started: bool,
    finished: bool,
    tool_seen: bool,
    next_tool: usize,
    next_block: u64,
    /// Gemini carries no per-chunk block end. Go's event stream keeps one text
    /// or thinking channel open across chunks and only closes it when a
    /// different part kind (or the finish reason) arrives, so the target can
    /// emit one client block/item for the whole run.
    content: Option<(BlockId, BlockKind)>,
    tolerance: Tolerance,
    tolerant: bool,
}

impl GeminiDecoder {
    fn with_tolerance(tolerant: bool) -> Self {
        Self {
            tolerant,
            ..Self::default()
        }
    }

    fn open_content(&mut self, kind: BlockKind, events: &mut Vec<Event>) -> BlockId {
        if let Some((block, open)) = self.content {
            if open == kind {
                return block;
            }
            events.push(Event::BlockEnd { block });
        }
        let block = self.block();
        self.content = Some((block, kind));
        events.push(Event::BlockStart { block, kind });
        block
    }

    fn close_content(&mut self, events: &mut Vec<Event>) {
        if let Some((block, _)) = self.content.take() {
            events.push(Event::BlockEnd { block });
        }
    }

    fn decode(
        &mut self,
        event: Option<&str>,
        value: &Value,
    ) -> Result<(Vec<Event>, bool), AdapterError> {
        if !self.tolerant && event.is_some() {
            return Err(AdapterError::new(
                "gemini stream frame carried an unexpected event name",
            ));
        }
        let chunk = as_object(value, "gemini stream chunk")?;
        if chunk.get("error").is_some_and(|value| !value.is_null()) {
            return Err(AdapterError::upstream_failed(
                "upstream reported a gemini stream error",
            ));
        }
        let mut events = Vec::new();
        if !self.started {
            self.started = true;
            events.push(Event::Start);
        }
        if self.finished {
            if let Some(raw_candidates) = chunk.get("candidates") {
                if (!raw_candidates.is_null() || !self.tolerant)
                    && !as_array(raw_candidates, "candidates")?.is_empty()
                {
                    return Err(AdapterError::new(
                        "gemini stream carried content after its finish reason",
                    ));
                }
            }
            if chunk
                .get("promptFeedback")
                .is_some_and(|value| !value.is_null() || !self.tolerant)
            {
                return Err(AdapterError::new(
                    "gemini stream carried prompt feedback after its finish reason",
                ));
            }
            if let Some(tokens) = gemini_tokens_from_value(value) {
                events.push(Event::Usage(tokens));
            }
            return Ok((events, false));
        }
        if let Some(raw_candidates) = chunk.get("candidates") {
            if !raw_candidates.is_null() || !self.tolerant {
                let candidates = as_array(raw_candidates, "candidates")?;
                if candidates.len() > 1 {
                    return Err(AdapterError::new(
                        "gemini stream carries more than one candidate",
                    ));
                }
                if let Some(raw_candidate) = candidates.first() {
                    let candidate = as_object(raw_candidate, "gemini candidate")?;
                    if let Some(content) = candidate.get("content") {
                        if !content.is_null() || !self.tolerant {
                            let content = as_object(content, "gemini candidate content")?;
                            self.decode_parts(content, &mut events)?;
                        }
                    }
                    let reason = opt_str(candidate, "finishReason")?.unwrap_or_default();
                    if !reason.is_empty() {
                        if self.finished {
                            return Err(AdapterError::new("gemini stream finish reason repeated"));
                        }
                        self.finished = true;
                        self.close_content(&mut events);
                        let finish = if self.tolerant {
                            gemini_stream_finish(reason, self.tool_seen)
                        } else {
                            gemini_stream_finish_strict(reason)?
                        };
                        if self.tolerant {
                            self.tolerance.check("gemini")?;
                        }
                        events.push(Event::Finish {
                            finish,
                            stop_sequence: None,
                            input_transformations: Vec::new(),
                        });
                    }
                }
            }
        }
        if let Some(raw_feedback) = chunk.get("promptFeedback") {
            if !raw_feedback.is_null() || !self.tolerant {
                let feedback = as_object(raw_feedback, "promptFeedback")?;
                let blocked =
                    opt_str(feedback, "blockReason")?.is_some_and(|reason| !reason.is_empty());
                if blocked {
                    if self.finished {
                        return Err(AdapterError::new("gemini stream finish reason repeated"));
                    }
                    self.finished = true;
                    self.close_content(&mut events);
                    if self.tolerant {
                        self.tolerance.check("gemini")?;
                    }
                    events.push(Event::Finish {
                        finish: Finish::ContentFilter,
                        stop_sequence: None,
                        input_transformations: Vec::new(),
                    });
                }
            }
        }
        if let Some(tokens) = gemini_tokens_from_value(value) {
            events.push(Event::Usage(tokens));
        }
        Ok((events, false))
    }

    /// Convert one candidate content object. Unknown part variants carry
    /// content this conversion cannot represent; they are skipped and their
    /// usable siblings still convert.
    fn decode_parts(
        &mut self,
        content: &Map<String, Value>,
        events: &mut Vec<Event>,
    ) -> Result<(), AdapterError> {
        let Some(raw_parts) = content.get("parts") else {
            return Ok(());
        };
        if raw_parts.is_null() && self.tolerant {
            return Ok(());
        }
        for raw_part in as_array(raw_parts, "gemini parts")? {
            let part = as_object(raw_part, "gemini part")?;
            if let Some(text) = opt_str(part, "text")? {
                let thought = part
                    .get("thought")
                    .and_then(Value::as_bool)
                    .unwrap_or(false);
                let signature = opt_str(part, "thoughtSignature")?
                    .filter(|signature| !signature.is_empty())
                    .map(str::to_string);
                if thought {
                    let block = self.open_content(BlockKind::Thinking, events);
                    if !text.is_empty() {
                        self.tolerance.usable();
                        events.push(Event::Thinking {
                            block,
                            text: text.to_string(),
                        });
                    }
                    if let Some(signature) = signature {
                        self.tolerance.usable();
                        events.push(Event::Signature { block, signature });
                    }
                    continue;
                }
                if !text.is_empty() || signature.is_some() {
                    self.tolerance.usable();
                    let block = self.open_content(BlockKind::Text, events);
                    events.push(Event::Text {
                        block,
                        text: text.to_string(),
                        signature,
                    });
                }
                continue;
            }
            if let Some(raw_call) = part.get("functionCall") {
                if raw_call.is_null() && !self.tolerant {
                    return Err(AdapterError::new("functionCall is not a JSON object"));
                }
                if raw_call.is_null() {
                    self.tolerance.skip(AdapterSchema::GeminiPartType);
                    continue;
                }
                let call = as_object(raw_call, "functionCall")?;
                let name = if self.tolerant {
                    opt_str(call, "name")?.unwrap_or("")
                } else {
                    req_str(call, "name")?
                };
                if name.is_empty() && self.tolerant {
                    // No usable tool call. Do not invent one; keep later parts.
                    self.tolerance.skip(AdapterSchema::GeminiFunctionName);
                    continue;
                }
                let signature = opt_str(part, "thoughtSignature")?
                    .filter(|signature| !signature.is_empty())
                    .map(str::to_string);
                // A function call is a complete part of its own.
                self.tolerance.usable();
                self.close_content(events);
                let block = self.block();
                let index = self.next_tool;
                self.next_tool += 1;
                self.tool_seen = true;
                let id = opt_str(call, "id")?.unwrap_or_default();
                events.push(Event::BlockStart {
                    block,
                    kind: BlockKind::Tool,
                });
                events.push(Event::ToolStart {
                    block,
                    index,
                    id: id.to_string(),
                    name: name.to_string(),
                    signature,
                });
                let arguments = if self.tolerant {
                    call.get("args")
                        .filter(|value| !value.is_null())
                        .cloned()
                        .unwrap_or_else(|| json!({}))
                } else {
                    call.get("args").cloned().unwrap_or_else(|| json!({}))
                };
                events.push(Event::ToolArgs {
                    block,
                    index,
                    text: serde_json::to_string(&arguments).unwrap_or_else(|_| "{}".into()),
                });
                events.push(Event::BlockEnd { block });
                continue;
            }
            if !self.tolerant {
                return Err(AdapterError::new(
                    "gemini stream part type is not supported",
                ));
            }
            self.tolerance.skip(AdapterSchema::GeminiPartType);
        }
        Ok(())
    }

    /// Gemini has no typed end marker: a clean framed EOF after the finish
    /// reason (or a prompt block) is the genuine terminal. An EOF without one
    /// is a truncated stream and never a success.
    fn finish_at_eof(&self) -> Result<(), AdapterError> {
        if !self.started || !self.finished {
            return Err(AdapterError::new(
                "gemini source stream ended without a finish reason",
            ));
        }
        Ok(())
    }

    fn block(&mut self) -> BlockId {
        let block = BlockId(self.next_block);
        self.next_block += 1;
        block
    }
}

/// Finite Gemini finish mapping. An unknown finish reason defaults to a normal
/// stop, or to tool completion when a usable function call was seen.
fn gemini_stream_finish(reason: &str, tool_calls: bool) -> Finish {
    match reason {
        "STOP" => {
            if tool_calls {
                Finish::ToolCalls
            } else {
                Finish::Stop
            }
        }
        "MAX_TOKENS" => Finish::Length,
        "SAFETY"
        | "RECITATION"
        | "BLOCKLIST"
        | "PROHIBITED_CONTENT"
        | "SPII"
        | "IMAGE_SAFETY"
        | "IMAGE_PROHIBITED_CONTENT"
        | "IMAGE_RECITATION" => Finish::ContentFilter,
        _ => {
            if tool_calls {
                Finish::ToolCalls
            } else {
                Finish::Stop
            }
        }
    }
}

/// The strict same-protocol Gemini finish vocabulary. Unknown values stay
/// errors.
fn gemini_stream_finish_strict(reason: &str) -> Result<Finish, AdapterError> {
    match reason {
        "STOP" => Ok(Finish::Stop),
        "MAX_TOKENS" => Ok(Finish::Length),
        "SAFETY"
        | "RECITATION"
        | "BLOCKLIST"
        | "PROHIBITED_CONTENT"
        | "SPII"
        | "IMAGE_SAFETY"
        | "IMAGE_PROHIBITED_CONTENT"
        | "IMAGE_RECITATION" => Ok(Finish::ContentFilter),
        _ => Err(AdapterError::new(
            "gemini stream finish reason is not recognized",
        )),
    }
}

#[derive(Default)]
pub(crate) struct OllamaDecoder {
    started: bool,
    finished: bool,
    tool_seen: bool,
    next_tool: usize,
    next_block: u64,
    /// Ollama NDJSON lines carry one content fragment each and no block end.
    /// Keep the text or thinking channel open across lines, matching the Go
    /// event stream, and close it only when another part kind or the done line
    /// arrives.
    content: Option<(BlockId, BlockKind)>,
    tolerance: Tolerance,
    tolerant: bool,
}

impl OllamaDecoder {
    fn with_tolerance(tolerant: bool) -> Self {
        Self {
            tolerant,
            ..Self::default()
        }
    }

    fn open_content(&mut self, kind: BlockKind, events: &mut Vec<Event>) -> BlockId {
        if let Some((block, open)) = self.content {
            if open == kind {
                return block;
            }
            events.push(Event::BlockEnd { block });
        }
        let block = self.block();
        self.content = Some((block, kind));
        events.push(Event::BlockStart { block, kind });
        block
    }

    fn close_content(&mut self, events: &mut Vec<Event>) {
        if let Some((block, _)) = self.content.take() {
            events.push(Event::BlockEnd { block });
        }
    }

    fn decode(
        &mut self,
        event: Option<&str>,
        value: &Value,
    ) -> Result<(Vec<Event>, bool), AdapterError> {
        if event.is_some() {
            return Err(AdapterError::new(
                "ollama stream line carried an unexpected event name",
            ));
        }
        let line = as_object(value, "ollama stream line")?;
        if line.get("error").is_some_and(|value| !value.is_null()) {
            return Err(AdapterError::upstream_failed(
                "upstream reported an ollama stream error",
            ));
        }
        let mut events = Vec::new();
        if !self.started {
            self.started = true;
            events.push(Event::Start);
        }
        if let Some(raw_message) = line.get("message") {
            if !raw_message.is_null() || !self.tolerant {
                let message = as_object(raw_message, "ollama stream message")?;
                // A role marker is metadata. An unknown or non-assistant role
                // is not converted into a different role; content siblings
                // still convert. The strict same-protocol path keeps its
                // historical rejection.
                if let Some(role) = opt_str(message, "role")? {
                    if !self.tolerant && !role.is_empty() && role != "assistant" {
                        return Err(AdapterError::new(
                            "ollama stream message role is not recognized",
                        ));
                    }
                }
                if let Some(thinking) =
                    opt_str(message, "thinking")?.filter(|text| !text.is_empty())
                {
                    self.tolerance.usable();
                    let block = self.open_content(BlockKind::Thinking, &mut events);
                    events.push(Event::Thinking {
                        block,
                        text: thinking.to_string(),
                    });
                }
                if let Some(text) = opt_str(message, "content")?.filter(|text| !text.is_empty()) {
                    self.tolerance.usable();
                    let block = self.open_content(BlockKind::Text, &mut events);
                    events.push(Event::Text {
                        block,
                        text: text.to_string(),
                        signature: None,
                    });
                }
                if let Some(raw_calls) = message.get("tool_calls") {
                    if !raw_calls.is_null() || !self.tolerant {
                        self.close_content(&mut events);
                        for raw_call in as_array(raw_calls, "ollama tool_calls")? {
                            let call = as_object(raw_call, "ollama tool call")?;
                            let Some(raw_function) = call.get("function") else {
                                if !self.tolerant {
                                    return Err(AdapterError::new(
                                        "tool call function is required",
                                    ));
                                }
                                self.tolerance.skip(AdapterSchema::OllamaFunctionName);
                                continue;
                            };
                            if raw_function.is_null() {
                                if !self.tolerant {
                                    return Err(AdapterError::new(
                                        "ollama tool call function is not a JSON object",
                                    ));
                                }
                                self.tolerance.skip(AdapterSchema::OllamaFunctionName);
                                continue;
                            }
                            let function = as_object(raw_function, "ollama tool call function")?;
                            let name = if self.tolerant {
                                opt_str(function, "name")?.unwrap_or("")
                            } else {
                                req_str(function, "name")?
                            };
                            if name.is_empty() && self.tolerant {
                                // No usable tool call. Do not invent a name.
                                self.tolerance.skip(AdapterSchema::OllamaFunctionName);
                                continue;
                            }
                            self.tolerance.usable();
                            let block = self.block();
                            let index = self.next_tool;
                            self.next_tool += 1;
                            self.tool_seen = true;
                            let id = opt_str(call, "id")?.unwrap_or_default();
                            let arguments = if self.tolerant {
                                function
                                    .get("arguments")
                                    .filter(|value| !value.is_null())
                                    .cloned()
                                    .unwrap_or_else(|| json!({}))
                            } else {
                                function
                                    .get("arguments")
                                    .cloned()
                                    .unwrap_or_else(|| json!({}))
                            };
                            events.push(Event::BlockStart {
                                block,
                                kind: BlockKind::Tool,
                            });
                            events.push(Event::ToolStart {
                                block,
                                index,
                                id: id.to_string(),
                                name: name.to_string(),
                                signature: None,
                            });
                            events.push(Event::ToolArgs {
                                block,
                                index,
                                text: serde_json::to_string(&arguments)
                                    .unwrap_or_else(|_| "{}".into()),
                            });
                            events.push(Event::BlockEnd { block });
                        }
                    }
                }
            }
        }
        let done = line.get("done").and_then(Value::as_bool).unwrap_or(false);
        if done {
            if self.finished {
                return Err(AdapterError::new("ollama stream done line repeated"));
            }
            self.finished = true;
            self.close_content(&mut events);
            let reason = opt_str(line, "done_reason")?.unwrap_or_default();
            let finish = if self.tolerant {
                match reason {
                    "stop" | "" => {
                        if self.tool_seen {
                            Finish::ToolCalls
                        } else {
                            Finish::Stop
                        }
                    }
                    "length" => Finish::Length,
                    _ => {
                        if self.tool_seen {
                            Finish::ToolCalls
                        } else {
                            Finish::Stop
                        }
                    }
                }
            } else {
                match reason {
                    "stop" | "" => {
                        if self.tool_seen {
                            Finish::ToolCalls
                        } else {
                            Finish::Stop
                        }
                    }
                    "length" => Finish::Length,
                    _ => {
                        return Err(AdapterError::new(
                            "ollama stream done reason is not recognized",
                        ))
                    }
                }
            };
            if self.tolerant {
                self.tolerance.check("ollama")?;
            }
            if let Some(tokens) =
                tokens_from_usage(crate::usage::usage_from_value(Protocol::Ollama, value))
            {
                events.push(Event::Usage(tokens));
            }
            events.push(Event::Finish {
                finish,
                stop_sequence: None,
                input_transformations: Vec::new(),
            });
        }
        Ok((events, self.finished))
    }

    fn block(&mut self) -> BlockId {
        let block = BlockId(self.next_block);
        self.next_block += 1;
        block
    }

    fn done(&mut self) -> Result<Vec<Event>, AdapterError> {
        Err(AdapterError::new(
            "ollama stream ended before its done line",
        ))
    }
}

fn gemini_tokens_from_value(value: &Value) -> Option<Tokens> {
    let metadata = value.get("usageMetadata")?.as_object()?;
    let read = |key: &str| metadata.get(key).and_then(Value::as_u64);
    let input = read("promptTokenCount");
    let candidates = read("candidatesTokenCount");
    let reasoning = read("thoughtsTokenCount");
    let output = match (candidates, reasoning) {
        (Some(candidates), Some(reasoning)) => candidates.checked_add(reasoning),
        _ => None,
    };
    let tokens = Tokens {
        input,
        output,
        cached_read: read("cachedContentTokenCount"),
        cache_write: None,
        reasoning,
    };
    if tokens.is_empty() {
        None
    } else {
        Some(tokens)
    }
}

fn tokens_from_usage(usage: Option<crate::usage::Usage>) -> Option<Tokens> {
    let usage = usage?;
    let tokens = Tokens {
        input: usage.input,
        output: usage.output,
        cached_read: usage.cached_read,
        cache_write: usage.cache_write,
        reasoning: None,
    };
    if tokens.is_empty() {
        None
    } else {
        Some(tokens)
    }
}

// ---------------------------------------------------------------------------
// Target encoders
// ---------------------------------------------------------------------------

pub(crate) enum Encoder {
    Chat(ChatEncoder),
    Responses(ResponsesEncoder),
    Messages(MessagesEncoder),
    Gemini(GeminiEncoder),
    Ollama(OllamaEncoder),
}

impl Encoder {
    pub(crate) fn new(
        to: Protocol,
        from: Protocol,
        public_model: &str,
        response_id: &str,
        max_waiting_tool_bytes: usize,
        budget: Arc<InFlightByteBudget>,
        tool_names: ToolNameMap,
    ) -> Self {
        match to {
            Protocol::OpenAiChat => Self::Chat(ChatEncoder::new(public_model, response_id)),
            Protocol::OpenAiResponses => Self::Responses(ResponsesEncoder::new(
                from,
                public_model,
                response_id,
                tool_names,
            )),
            Protocol::AnthropicMessages => Self::Messages(MessagesEncoder::new(
                from,
                public_model,
                response_id,
                max_waiting_tool_bytes,
                budget,
                tool_names,
            )),
            Protocol::Gemini => Self::Gemini(GeminiEncoder::new(from, public_model, response_id)),
            Protocol::Ollama => Self::Ollama(OllamaEncoder::new(public_model, response_id)),
        }
    }

    /// Validate a target-side compatibility rule without emitting bytes. The
    /// event codec calls this before it releases buffered close frames so an
    /// unsupported record leaves the same valid prefix Go would have sent.
    pub(crate) fn check(&self, event: &Event) -> Result<(), AdapterError> {
        match self {
            Encoder::Responses(e) => e.check(event),
            Encoder::Chat(_) | Encoder::Messages(_) | Encoder::Gemini(_) | Encoder::Ollama(_) => {
                Ok(())
            }
        }
    }

    pub(crate) fn encode(&mut self, event: Event) -> Result<Encoded, AdapterError> {
        self.check(&event)?;
        match self {
            Encoder::Chat(e) => e.encode(event),
            Encoder::Responses(e) => e.encode(event),
            Encoder::Messages(e) => e.encode(event),
            Encoder::Gemini(e) => e.encode(event),
            Encoder::Ollama(e) => e.encode(event),
        }
    }

    pub(crate) fn finish(&mut self) -> Result<Encoded, AdapterError> {
        match self {
            Encoder::Chat(e) => e.finish(),
            Encoder::Responses(e) => e.finish(),
            Encoder::Messages(e) => e.finish(),
            Encoder::Gemini(e) => e.finish(),
            Encoder::Ollama(e) => e.finish(),
        }
    }

    pub(crate) fn drain(&mut self) -> Result<Encoded, AdapterError> {
        match self {
            Encoder::Messages(e) => e.drain(),
            Encoder::Responses(e) => e.drain(),
            Encoder::Chat(_) | Encoder::Gemini(_) | Encoder::Ollama(_) => Ok(Encoded::default()),
        }
    }

    fn take_lease(&mut self) -> Option<BudgetLease> {
        if let Encoder::Messages(encoder) = self {
            encoder.take_lease()
        } else {
            None
        }
    }

    pub(crate) fn abort(&mut self) {
        match self {
            Encoder::Messages(e) => e.abort(),
            Encoder::Responses(e) => e.abort(),
            Encoder::Chat(_) | Encoder::Gemini(_) | Encoder::Ollama(_) => {}
        }
    }
}

/// OpenAI Chat target. Chat can stream interleaved tool argument fragments
/// natively, so no tool buffering is needed.
pub(crate) struct ChatEncoder {
    model: String,
    id: String,
    created: i64,
    started: bool,
    usage: Tokens,
    finish: Option<Finish>,
    generated: usize,
}

impl ChatEncoder {
    fn new(public_model: &str, response_id: &str) -> Self {
        Self {
            model: public_model.to_string(),
            id: if response_id.is_empty() {
                "chatcmpl-stream".to_string()
            } else {
                response_id.to_string()
            },
            created: now_seconds(),
            started: false,
            usage: Tokens::default(),
            finish: None,
            generated: 0,
        }
    }

    fn ensure_started(&mut self) -> Result<Vec<Vec<u8>>, AdapterError> {
        if self.started {
            return Ok(Vec::new());
        }
        self.started = true;
        Ok(vec![self.start_frame()])
    }

    fn start_frame(&self) -> Vec<u8> {
        const PREFIX: &[u8] = b"data: {\"choices\":[{\"delta\":{\"content\":\"\",\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":";
        const ID: &[u8] = b",\"id\":";
        const MODEL: &[u8] = b",\"model\":";
        const END: &[u8] = b",\"object\":\"chat.completion.chunk\"}\n\n";
        let capacity = PREFIX.len()
            + decimal_len_i64(self.created)
            + ID.len()
            + json_string_len(&self.id)
            + MODEL.len()
            + json_string_len(&self.model)
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(PREFIX);
        write_decimal_i64(&mut out, self.created);
        out.extend_from_slice(ID);
        write_json_string(&mut out, &self.id);
        out.extend_from_slice(MODEL);
        write_json_string(&mut out, &self.model);
        out.extend_from_slice(END);
        out
    }

    fn content_frame(&self, text: &str) -> Vec<u8> {
        const PREFIX: &[u8] = b"data: {\"choices\":[{\"delta\":{\"content\":";
        const CONTENT_END: &[u8] = b"},\"finish_reason\":null,\"index\":0}],\"created\":";
        const ID: &[u8] = b",\"id\":";
        const MODEL: &[u8] = b",\"model\":";
        const END: &[u8] = b",\"object\":\"chat.completion.chunk\"}\n\n";
        let capacity = PREFIX.len()
            + json_string_len(text)
            + CONTENT_END.len()
            + decimal_len_i64(self.created)
            + ID.len()
            + json_string_len(&self.id)
            + MODEL.len()
            + json_string_len(&self.model)
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(PREFIX);
        write_json_string(&mut out, text);
        out.extend_from_slice(CONTENT_END);
        write_decimal_i64(&mut out, self.created);
        out.extend_from_slice(ID);
        write_json_string(&mut out, &self.id);
        out.extend_from_slice(MODEL);
        write_json_string(&mut out, &self.model);
        out.extend_from_slice(END);
        out
    }

    fn text_chunk(&mut self, text: &str) -> Result<Vec<Vec<u8>>, AdapterError> {
        if !self.started {
            // A text delta installs the start frame and its own frame together.
            self.started = true;
            return Ok(vec![self.start_frame(), self.content_frame(text)]);
        }
        Ok(vec![self.content_frame(text)])
    }

    fn chunk(&mut self, delta: Value, finish: Value) -> Result<Vec<Vec<u8>>, AdapterError> {
        // Choice members sort as delta, finish_reason, index, and frame
        // members as choices, created, id, model, object. Writing the fixed
        // shape directly avoids cloning the identity into a value tree and
        // growing a second serialization buffer for every chunk.
        const PREFIX: &[u8] = b"data: {\"choices\":[{\"delta\":";
        const FINISH: &[u8] = b",\"finish_reason\":";
        const AFTER: &[u8] = b",\"index\":0}],\"created\":";
        const ID: &[u8] = b",\"id\":";
        const MODEL: &[u8] = b",\"model\":";
        const END: &[u8] = b",\"object\":\"chat.completion.chunk\"}\n\n";
        let was_started = self.started;
        let mut frames = self.ensure_started()?;
        let capacity = PREFIX.len()
            + 128
            + FINISH.len()
            + 8
            + AFTER.len()
            + decimal_len_i64(self.created)
            + ID.len()
            + json_string_len(&self.id)
            + MODEL.len()
            + json_string_len(&self.model)
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(PREFIX);
        serde_json::to_writer(&mut out, &delta)
            .expect("JSON delta fields serialize to a byte vector");
        out.extend_from_slice(FINISH);
        serde_json::to_writer(&mut out, &finish)
            .expect("JSON finish field serializes to a byte vector");
        out.extend_from_slice(AFTER);
        write_decimal_i64(&mut out, self.created);
        out.extend_from_slice(ID);
        write_json_string(&mut out, &self.id);
        out.extend_from_slice(MODEL);
        write_json_string(&mut out, &self.model);
        out.extend_from_slice(END);
        if was_started {
            return Ok(vec![out]);
        }
        let start = frames.pop().expect("first chunk carries its start frame");
        Ok(vec![start, out])
    }

    fn encode(&mut self, event: Event) -> Result<Encoded, AdapterError> {
        match event {
            // Go's Chat encoder writes the role prefix on the source start
            // record, before any content. A later source error or truncation
            // must therefore keep that valid prefix instead of losing it
            // behind a lazy first-content emission.
            Event::Start => {
                let frames = self.ensure_started()?;
                Ok(Encoded::new(frames, false))
            }
            Event::BlockStart { .. } => Ok(Encoded::default()),
            Event::ToolNamespace { .. } => Ok(Encoded::default()),
            Event::Text {
                text, signature, ..
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini text signatures cannot be represented in openai-chat",
                    ));
                }
                let semantic = !text.is_empty();
                if self.started {
                    // Steady Chat delta: one frame, so no batch container is
                    // allocated for it.
                    return Ok(Encoded::one(self.content_frame(&text), semantic));
                }
                self.text_chunk(&text)
                    .map(|frames| Encoded::new(frames, semantic))
            }
            Event::Thinking { text, .. } => {
                let semantic = !text.is_empty();
                self.chunk(json!({"reasoning_content": text}), Value::Null)
                    .map(|frames| Encoded::new(frames, semantic))
            }
            Event::Signature { .. } => Err(AdapterError::new(
                "thinking signatures cannot be represented in openai-chat",
            )),
            Event::Opaque { .. } => Err(AdapterError::new(
                "sealed reasoning cannot be represented in openai-chat",
            )),
            Event::Image {
                media_type, data, ..
            } => {
                // Chat has no answer-image member for a URL; keeping the
                // source domain out of the client matches the other targets.
                if data.is_empty() || media_type.is_empty() {
                    return Ok(Encoded::default());
                }
                let image_url = format!("data:{media_type};base64,{data}");
                self.chunk(
                    json!({"images": [{
                        "type": "image_url",
                        "image_url": {"url": image_url},
                    }]}),
                    Value::Null,
                )
                .map(|frames| Encoded::new(frames, true))
            }
            Event::ToolStart {
                index,
                id,
                name,
                signature,
                ..
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini tool signatures cannot be represented in openai-chat",
                    ));
                }
                self.generated += 1;
                let id = if id.is_empty() {
                    format!("call_{}", self.generated)
                } else {
                    id
                };
                self.chunk(
                    json!({"tool_calls": [{
                        "index": index,
                        "id": id,
                        "type": "function",
                        "function": {"name": name, "arguments": ""},
                    }]}),
                    Value::Null,
                )
                .map(|frames| Encoded::new(frames, true))
            }
            Event::ToolArgs { index, text, .. } => {
                let semantic = !text.is_empty();
                self.chunk(
                    json!({"tool_calls": [{
                        "index": index,
                        "function": {"arguments": text},
                    }]}),
                    Value::Null,
                )
                .map(|frames| Encoded::new(frames, semantic))
            }
            Event::BlockEnd { .. } => Ok(Encoded::default()),
            // The assistant-message phase does not exist on the Chat wire.
            Event::Phase { .. } => Ok(Encoded::default()),
            Event::Usage(tokens) => {
                self.usage.merge(tokens);
                Ok(Encoded::default())
            }
            Event::Finish {
                finish,
                stop_sequence: _,
                input_transformations: _,
            } => {
                if self.finish.replace(finish).is_some() {
                    return Err(AdapterError::new(
                        "target openai-chat stream received two finish reasons",
                    ));
                }
                Ok(Encoded::default())
            }
        }
    }

    fn finish(&mut self) -> Result<Encoded, AdapterError> {
        let finish = self.finish.ok_or_else(|| {
            AdapterError::new("source stream ended without a finish reason for openai-chat")
        })?;
        let mut frames = self.ensure_started()?;
        frames.extend(self.chunk(json!({}), json!(finish.chat_reason()))?);
        if !self.usage.is_empty() {
            let value = json!({
                "id": self.id,
                "object": "chat.completion.chunk",
                "created": self.created,
                "model": self.model,
                "choices": [],
                "usage": chat_usage(self.usage),
            });
            frames.push(json_event(None, &value));
        }
        frames.push(encode_event(None, "[DONE]"));
        Ok(Encoded::terminal(frames))
    }
}

/// Anthropic Messages target. Content blocks are contiguous, so source blocks
/// are emitted in strict FIFO start order. The head block streams immediately;
/// every later block retains whole deltas (never coalescing their boundaries)
/// until each predecessor genuinely ends. A held tool block is opened exactly
/// once: it is never closed and reopened under the same ID.
pub(crate) struct MessagesEncoder {
    from: Protocol,
    model: String,
    id: String,
    started: bool,
    next_index: usize,
    queue: BlockQueue,
    blocks: BlockMap,
    closed_through: Option<BlockId>,
    usage: Tokens,
    finish: Option<Finish>,
    /// The source terminal was accepted and the target terminal may be
    /// emitted once the bounded promoted backlog drains.
    finished: bool,
    terminal_emitted: bool,
    stop_sequence: Option<String>,
    retained: Retained,
    max_waiting_tool_bytes: usize,
    waiting_tool_bytes: usize,
    budget: Arc<InFlightByteBudget>,
    /// Bytes held by encoder state (block metadata and not-yet-emitted
    /// payload). Excludes payload already detached into an emitted step.
    reserved: usize,
    /// Reserved bytes already detached into the next emitted step, not yet
    /// returned to the budget because the step may still be in flight.
    lease_pending: usize,
    /// Already emitted tool identities. Anthropic tool IDs must be unique, so
    /// two source IDs that sanitize to the same wire ID are rejected.
    tool_ids: BTreeSet<String>,
    /// The fixed image notice is emitted once per response.
    image_notice: bool,
    /// Selected-attempt aliases used to restore plain long Messages names.
    tool_names: ToolNameMap,
    /// Tool ordinals whose native Responses function-call namespace is
    /// nonempty. The namespace event arrives before the identity-bearing
    /// tool start; it suppresses an ordinary Messages alias restore.
    native_tool_namespaces: BTreeSet<usize>,
}

struct InterleaveBlock {
    kind: BlockKind,
    tool: Option<BufferedTool>,
    opaque: Option<String>,
    target_index: Option<usize>,
    open: bool,
    ended: bool,
    segments: VecDeque<BlockSegment>,
    /// Leading segments that were retained while this block waited.
    reserved_segments: usize,
    /// Shared-budget bytes held for retained payload (segments and opaque).
    payload_reserved: usize,
    /// Shared-budget bytes held for block metadata and tool identity.
    meta_reserved: usize,
    /// Per-stream waiting tool-argument bytes held by this block.
    waiting_tool_bytes: usize,
}

/// Block state for the common single-block stream lives inline; a second block
/// spills into the ordered map. A `BTreeMap` node for one block reserves eleven
/// value slots, which is more than the block metadata itself.
#[derive(Default)]
struct BlockMap {
    first: Option<(BlockId, InterleaveBlock)>,
    rest: BTreeMap<BlockId, InterleaveBlock>,
}

impl BlockMap {
    fn len(&self) -> usize {
        usize::from(self.first.is_some()) + self.rest.len()
    }

    fn contains_key(&self, block: &BlockId) -> bool {
        self.first.as_ref().is_some_and(|(first, _)| first == block)
            || self.rest.contains_key(block)
    }

    fn get(&self, block: &BlockId) -> Option<&InterleaveBlock> {
        match &self.first {
            Some((first, state)) if first == block => Some(state),
            _ => self.rest.get(block),
        }
    }

    fn get_mut(&mut self, block: &BlockId) -> Option<&mut InterleaveBlock> {
        match self.first.as_mut() {
            Some((first, state)) if first == block => Some(state),
            _ => self.rest.get_mut(block),
        }
    }

    fn insert(&mut self, block: BlockId, state: InterleaveBlock) {
        if let Some((first, existing)) = self.first.as_mut() {
            if *first == block {
                *existing = state;
            } else {
                self.rest.insert(block, state);
            }
        } else {
            self.first = Some((block, state));
        }
    }

    fn remove(&mut self, block: &BlockId) -> Option<InterleaveBlock> {
        if self.first.as_ref().is_some_and(|(first, _)| first == block) {
            return self.first.take().map(|(_, state)| state);
        }
        self.rest.remove(block)
    }

    fn clear(&mut self) {
        self.first = None;
        self.rest.clear();
    }

    fn values(&self) -> impl Iterator<Item = &InterleaveBlock> {
        self.first
            .iter()
            .map(|(_, state)| state)
            .chain(self.rest.values())
    }
}

/// FIFO block order with its first entry inline. The order is independent of
/// block IDs because a source may reuse or reorder its own indices.
#[derive(Default)]
struct BlockQueue {
    first: Option<BlockId>,
    rest: VecDeque<BlockId>,
}

impl BlockQueue {
    fn push_back(&mut self, block: BlockId) {
        match self.first {
            Some(_) => self.rest.push_back(block),
            None => self.first = Some(block),
        }
    }

    fn front(&self) -> Option<&BlockId> {
        self.first.as_ref()
    }

    fn pop_front(&mut self) -> Option<BlockId> {
        let block = self.first.take()?;
        self.first = self.rest.pop_front();
        Some(block)
    }

    fn is_empty(&self) -> bool {
        self.first.is_none()
    }

    fn any(&self, mut predicate: impl FnMut(&BlockId) -> bool) -> bool {
        if self.first.as_ref().is_some_and(&mut predicate) {
            return true;
        }
        self.rest.iter().any(predicate)
    }
}

struct BufferedTool {
    id: String,
    name: String,
}

enum BlockSegment {
    Text(String),
    Thinking(String),
    ToolArgs(String),
    Signature(String),
}

impl BlockSegment {
    fn len(&self) -> usize {
        match self {
            Self::Text(text)
            | Self::Thinking(text)
            | Self::ToolArgs(text)
            | Self::Signature(text) => text.len(),
        }
    }
}

impl MessagesEncoder {
    fn new(
        from: Protocol,
        public_model: &str,
        response_id: &str,
        max_waiting_tool_bytes: usize,
        budget: Arc<InFlightByteBudget>,
        tool_names: ToolNameMap,
    ) -> Self {
        Self {
            from,
            model: public_model.to_string(),
            id: if response_id.is_empty() {
                "msg_stream".to_string()
            } else {
                response_id.to_string()
            },
            started: false,
            next_index: 0,
            queue: BlockQueue::default(),
            blocks: BlockMap::default(),
            closed_through: None,
            usage: Tokens::default(),
            finish: None,
            finished: false,
            terminal_emitted: false,
            stop_sequence: None,
            retained: Retained::default(),
            max_waiting_tool_bytes,
            waiting_tool_bytes: 0,
            budget,
            reserved: 0,
            lease_pending: 0,
            tool_ids: BTreeSet::new(),
            image_notice: false,
            tool_names,
            native_tool_namespaces: BTreeSet::new(),
        }
    }

    fn ensure_started(&mut self) -> Result<Vec<Vec<u8>>, AdapterError> {
        if self.started {
            return Ok(Vec::new());
        }
        self.started = true;
        Ok(vec![self.start_frame()])
    }

    /// Message start is a fixed frame except for its identity and the usage
    /// observed so far. Writing it directly keeps the one-time lifecycle frame
    /// from building and serializing a complete value tree.
    fn start_frame(&self) -> Vec<u8> {
        const PREFIX: &[u8] = b"event: message_start\ndata: {\"message\":{\"content\":[],\"id\":";
        const MODEL: &[u8] = b",\"model\":";
        const AFTER: &[u8] = b",\"role\":\"assistant\",\"stop_reason\":null,\"stop_sequence\":null,\"type\":\"message\",\"usage\":";
        const END: &[u8] = b"},\"type\":\"message_start\"}\n\n";
        let usage = messages_usage(self.usage);
        let capacity = PREFIX.len()
            + json_string_len(&self.id)
            + MODEL.len()
            + json_string_len(&self.model)
            + AFTER.len()
            + messages_usage_len(self.usage)
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(PREFIX);
        write_json_string(&mut out, &self.id);
        out.extend_from_slice(MODEL);
        write_json_string(&mut out, &self.model);
        out.extend_from_slice(AFTER);
        serde_json::to_writer(&mut out, &usage)
            .expect("JSON usage fields serialize to a byte vector");
        out.extend_from_slice(END);
        debug_assert_eq!(out.len(), capacity, "message start sized exactly");
        out
    }

    fn event(&self, kind: &str, value: Value) -> Vec<u8> {
        json_event(Some(kind), &value)
    }

    /// One `content_block_start` frame. Outer and block members are written in
    /// sorted order, so a caller supplies only the block body and its length.
    fn content_block_start_frame(
        index: u64,
        payload_len: usize,
        write_payload: impl FnOnce(&mut Vec<u8>),
    ) -> Vec<u8> {
        const PREFIX: &[u8] = b"event: content_block_start\ndata: {\"content_block\":";
        const INDEX: &[u8] = b",\"index\":";
        const END: &[u8] = b",\"type\":\"content_block_start\"}\n\n";
        let capacity =
            PREFIX.len() + payload_len + INDEX.len() + decimal_len_u64(index) + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(PREFIX);
        write_payload(&mut out);
        out.extend_from_slice(INDEX);
        write_decimal(&mut out, index);
        out.extend_from_slice(END);
        out
    }

    fn segment_delta(&self, index: usize, segment: BlockSegment) -> Vec<u8> {
        const PREFIX: &[u8] = b"event: content_block_delta\ndata: {\"delta\":{\"";
        const KEY: &[u8] = b"\":";
        const DELTA_TYPE: &[u8] = b",\"type\":\"";
        const INDEX: &[u8] = b"\"},\"index\":";
        const END: &[u8] = b",\"type\":\"content_block_delta\"}\n\n";
        let (kind, key, text) = match segment {
            BlockSegment::Text(text) => ("text_delta", "text", text),
            BlockSegment::Thinking(text) => ("thinking_delta", "thinking", text),
            BlockSegment::ToolArgs(text) => ("input_json_delta", "partial_json", text),
            BlockSegment::Signature(text) => ("signature_delta", "signature", text),
        };
        let index = index as u64;
        let capacity = PREFIX.len()
            + key.len()
            + KEY.len()
            + json_string_len(&text)
            + DELTA_TYPE.len()
            + kind.len()
            + INDEX.len()
            + decimal_len_u64(index)
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(PREFIX);
        out.extend_from_slice(key.as_bytes());
        out.extend_from_slice(KEY);
        write_json_string(&mut out, &text);
        out.extend_from_slice(DELTA_TYPE);
        out.extend_from_slice(kind.as_bytes());
        out.extend_from_slice(INDEX);
        write_decimal(&mut out, index);
        out.extend_from_slice(END);
        out
    }

    fn overflow(message: &'static str) -> AdapterError {
        AdapterError::interleave_overflow(message)
    }

    fn reserve_budget(&mut self, bytes: usize) -> Result<(), AdapterError> {
        if !self.budget.try_reserve(bytes) {
            return Err(Self::overflow(
                "interleaved waiting payload exceeds the shared in-flight budget",
            ));
        }
        self.reserved = self.reserved.saturating_add(bytes);
        Ok(())
    }

    fn release_budget(&mut self, bytes: usize) {
        if bytes == 0 {
            return;
        }
        self.reserved = self.reserved.saturating_sub(bytes);
        self.budget.release(bytes);
    }

    fn release_all(&mut self) {
        let bytes = self
            .reserved
            .saturating_add(std::mem::take(&mut self.lease_pending));
        self.reserved = 0;
        self.budget.release(bytes);
    }

    fn take_lease(&mut self) -> Option<BudgetLease> {
        if self.lease_pending == 0 {
            return None;
        }
        let bytes = std::mem::take(&mut self.lease_pending);
        Some(BudgetLease {
            budget: self.budget.clone(),
            bytes,
        })
    }

    fn abort(&mut self) {
        self.blocks.clear();
        self.queue = BlockQueue::default();
        self.tool_ids.clear();
        self.native_tool_namespaces.clear();
        self.closed_through = None;
        self.waiting_tool_bytes = 0;
        self.image_notice = false;
        self.release_all();
    }

    fn block(&mut self, block: BlockId) -> Result<&mut InterleaveBlock, AdapterError> {
        self.blocks
            .get_mut(&block)
            .ok_or_else(|| AdapterError::new("interleaved block state disappeared"))
    }

    fn create_block(
        &mut self,
        block: BlockId,
        kind: BlockKind,
        tool: Option<BufferedTool>,
    ) -> Result<(), AdapterError> {
        if self.blocks.contains_key(&block) {
            return Err(AdapterError::new("source block started twice"));
        }
        if self.closed_through.is_some_and(|closed| block <= closed) {
            return Err(AdapterError::new(
                "source block was reopened after it ended",
            ));
        }
        if self.blocks.len() >= MAX_INTERLEAVE_BLOCKS {
            return Err(Self::overflow("too many interleaved source blocks"));
        }
        let meta = INTERLEAVE_BLOCK_OVERHEAD
            + tool
                .as_ref()
                .map_or(0, |tool| tool.id.len().saturating_add(tool.name.len()));
        self.reserve_budget(meta)?;
        self.blocks.insert(
            block,
            InterleaveBlock {
                kind,
                tool,
                opaque: None,
                target_index: None,
                open: false,
                ended: false,
                segments: VecDeque::new(),
                reserved_segments: 0,
                payload_reserved: 0,
                meta_reserved: meta,
                waiting_tool_bytes: 0,
            },
        );
        self.queue.push_back(block);
        Ok(())
    }

    fn ensure_block(&mut self, block: BlockId, kind: BlockKind) -> Result<(), AdapterError> {
        if let Some(existing) = self.blocks.get(&block) {
            if existing.kind != kind {
                return Err(AdapterError::new(
                    "source block changed its content channel",
                ));
            }
            return Ok(());
        }
        self.create_block(block, kind, None)
    }

    /// Bind the identity carried by a tool-start event to its block. Gemini and
    /// Ollama announce a tool block before the identity-bearing start event,
    /// while Chat and Responses start the block with that event. Both source
    /// shapes must reserve the same identity bytes.
    fn attach_tool(
        &mut self,
        block: BlockId,
        id: String,
        name: String,
    ) -> Result<(), AdapterError> {
        if let Some(existing) = self.blocks.get(&block) {
            if existing.kind != BlockKind::Tool {
                return Err(AdapterError::new(
                    "source block changed its content channel",
                ));
            }
            if existing.tool.is_some() || existing.ended {
                return Err(AdapterError::new("source block started twice"));
            }
            let charge = id.len().saturating_add(name.len());
            self.reserve_budget(charge)?;
            let state = self.block(block)?;
            state.meta_reserved = state.meta_reserved.saturating_add(charge);
            state.tool = Some(BufferedTool { id, name });
            return Ok(());
        }
        self.create_block(block, BlockKind::Tool, Some(BufferedTool { id, name }))
    }

    fn push_segment(
        &mut self,
        block: BlockId,
        kind: BlockKind,
        segment: BlockSegment,
    ) -> Result<Encoded, AdapterError> {
        let text_len = match &segment {
            BlockSegment::Text(text)
            | BlockSegment::Thinking(text)
            | BlockSegment::ToolArgs(text)
            | BlockSegment::Signature(text) => text.len(),
        };
        let is_head = self.queue.front() == Some(&block);
        {
            let state = self.block(block)?;
            if state.kind != kind {
                return Err(AdapterError::new(
                    "source delta does not match its content block",
                ));
            }
            if state.ended {
                return Err(AdapterError::new(
                    "source delta arrived after its block ended",
                ));
            }
            if matches!(segment, BlockSegment::ToolArgs(_)) && !state.open && state.tool.is_none() {
                return Err(AdapterError::new(
                    "tool arguments target an unknown tool block",
                ));
            }
            if state.opaque.is_some() {
                return Err(AdapterError::new(
                    "sealed reasoning cannot be followed by streaming deltas",
                ));
            }
            if !is_head && state.segments.len() >= MAX_INTERLEAVE_SEGMENTS {
                return Err(Self::overflow("too many retained delta fragments"));
            }
        }
        if !is_head {
            if matches!(segment, BlockSegment::ToolArgs(_))
                && text_len
                    > self
                        .max_waiting_tool_bytes
                        .saturating_sub(self.waiting_tool_bytes)
            {
                return Err(Self::overflow(
                    "waiting tool arguments exceed the per-stream limit",
                ));
            }
            let charge = text_len.saturating_add(INTERLEAVE_FRAGMENT_OVERHEAD);
            self.reserve_budget(charge)?;
            let add_waiting = matches!(segment, BlockSegment::ToolArgs(_));
            {
                let state = self.block(block)?;
                state.payload_reserved = state.payload_reserved.saturating_add(charge);
                state.reserved_segments = state.reserved_segments.saturating_add(1);
                if add_waiting {
                    state.waiting_tool_bytes = state.waiting_tool_bytes.saturating_add(text_len);
                }
                state.segments.push_back(segment);
            }
            if add_waiting {
                self.waiting_tool_bytes = self.waiting_tool_bytes.saturating_add(text_len);
            }
            Ok(Encoded::default())
        } else if let Some(index) = self.block(block)?.target_index {
            debug_assert!(self.block(block)?.segments.is_empty());
            Ok(Encoded::new(vec![self.segment_delta(index, segment)], true))
        } else {
            self.block(block)?.segments.push_back(segment);
            self.flush_head()
        }
    }

    /// Start the head block without formatting any of its pending fragments.
    fn activate(&mut self, block: BlockId) -> Result<Encoded, AdapterError> {
        let index = self.next_index;
        self.next_index += 1;
        let (kind, tool, opaque, waiting) = {
            let state = self.block(block)?;
            state.open = true;
            state.target_index = Some(index);
            let waiting = std::mem::take(&mut state.waiting_tool_bytes);
            (state.kind, state.tool.take(), state.opaque.take(), waiting)
        };
        if waiting > 0 {
            self.waiting_tool_bytes = self.waiting_tool_bytes.saturating_sub(waiting);
        }
        let need_start = !self.started;
        let mut frames = Vec::with_capacity(usize::from(need_start) + 1);
        if need_start {
            self.started = true;
            frames.push(self.start_frame());
        }
        let semantic = tool.is_some() || opaque.is_some();
        const TEXT: &[u8] = b"{\"text\":\"\",\"type\":\"text\"}";
        const REDACTED_PREFIX: &[u8] = b"{\"data\":";
        const REDACTED_SUFFIX: &[u8] = b",\"type\":\"redacted_thinking\"}";
        const THINKING: &[u8] = b"{\"signature\":\"\",\"thinking\":\"\",\"type\":\"thinking\"}";
        const TOOL_PREFIX: &[u8] = b"{\"id\":";
        const TOOL_NAME: &[u8] = b",\"input\":{},\"name\":";
        const TOOL_SUFFIX: &[u8] = b",\"type\":\"tool_use\"}";
        let index_u64 = index as u64;
        let frame = match kind {
            BlockKind::Text => Self::content_block_start_frame(index_u64, TEXT.len(), |out| {
                out.extend_from_slice(TEXT);
            }),
            BlockKind::Thinking => match opaque {
                Some(data) => {
                    let charge = {
                        let state = self.block(block)?;
                        std::mem::take(&mut state.payload_reserved)
                    };
                    // Sealed reasoning moves into the start frame, so its
                    // reservation follows that frame until it is emitted.
                    self.detach_payload(charge);
                    let payload_len =
                        REDACTED_PREFIX.len() + json_string_len(&data) + REDACTED_SUFFIX.len();
                    Self::content_block_start_frame(index_u64, payload_len, |out| {
                        out.extend_from_slice(REDACTED_PREFIX);
                        write_json_string(out, &data);
                        out.extend_from_slice(REDACTED_SUFFIX);
                    })
                }
                None => Self::content_block_start_frame(index_u64, THINKING.len(), |out| {
                    out.extend_from_slice(THINKING);
                }),
            },
            BlockKind::Tool => {
                let tool = tool.ok_or_else(|| AdapterError::new("tool block lost its identity"))?;
                let charge = tool.id.len() + tool.name.len();
                self.block(block)?.meta_reserved -= charge;
                self.detach_payload(charge);
                let id = if tool.id.is_empty() {
                    "toolu_empty"
                } else {
                    &tool.id
                };
                let payload_len = TOOL_PREFIX.len()
                    + json_string_len(id)
                    + TOOL_NAME.len()
                    + json_string_len(&tool.name)
                    + TOOL_SUFFIX.len();
                Self::content_block_start_frame(index_u64, payload_len, |out| {
                    out.extend_from_slice(TOOL_PREFIX);
                    write_json_string(out, id);
                    out.extend_from_slice(TOOL_NAME);
                    write_json_string(out, &tool.name);
                    out.extend_from_slice(TOOL_SUFFIX);
                })
            }
        };
        frames.push(frame);
        Ok(Encoded::new(frames, semantic))
    }

    fn detach_payload(&mut self, bytes: usize) {
        if bytes == 0 {
            return;
        }
        self.reserved = self.reserved.saturating_sub(bytes);
        self.lease_pending = self.lease_pending.saturating_add(bytes);
    }

    fn emit_head_segment(&mut self, block: BlockId) -> Result<Option<Encoded>, AdapterError> {
        let state = self.block(block)?;
        let Some(segment) = state.segments.pop_front() else {
            return Ok(None);
        };
        if state.segments.is_empty() {
            state.segments = VecDeque::new();
        } else if state.segments.len() <= state.segments.capacity() / 4 {
            state.segments.shrink_to_fit();
        }
        let index = state
            .target_index
            .ok_or_else(|| AdapterError::new("interleaved head block lost its target index"))?;
        let charge = if state.reserved_segments > 0 {
            state.reserved_segments -= 1;
            segment.len().saturating_add(INTERLEAVE_FRAGMENT_OVERHEAD)
        } else {
            0
        };
        state.payload_reserved -= charge;
        self.detach_payload(charge);
        Ok(Some(Encoded::new(
            vec![self.segment_delta(index, segment)],
            true,
        )))
    }

    fn close_block(&mut self, block: BlockId) -> Vec<Vec<u8>> {
        self.closed_through = Some(
            self.closed_through
                .map_or(block, |closed| closed.max(block)),
        );
        let Some(state) = self.blocks.get_mut(&block) else {
            return Vec::new();
        };
        let index = state.target_index;
        let meta = std::mem::take(&mut state.meta_reserved);
        let payload = std::mem::take(&mut state.payload_reserved);
        let waiting = std::mem::take(&mut state.waiting_tool_bytes);
        let open = state.open;
        debug_assert!(
            state.segments.is_empty(),
            "a target block closes only after its segments were emitted"
        );
        if waiting > 0 {
            self.waiting_tool_bytes = self.waiting_tool_bytes.saturating_sub(waiting);
        }
        if payload > 0 {
            self.release_budget(payload);
        }
        if meta > 0 {
            self.release_budget(meta);
        }
        match index {
            Some(index) if open => vec![self.event(
                "content_block_stop",
                json!({"type": "content_block_stop", "index": index}),
            )],
            _ => Vec::new(),
        }
    }

    /// Promote ended head blocks and emit retained payload in bounded steps.
    /// An empty source block never materializes a target block.
    fn flush_head(&mut self) -> Result<Encoded, AdapterError> {
        while let Some(&block) = self.queue.front() {
            let (open, ended, has_content) = {
                let state = self.block(block)?;
                (
                    state.open,
                    state.ended,
                    !state.segments.is_empty() || state.opaque.is_some() || state.tool.is_some(),
                )
            };
            if !open {
                if has_content {
                    return self.activate(block);
                }
            } else if let Some(delta) = self.emit_head_segment(block)? {
                return Ok(delta);
            }
            if !ended {
                return Ok(Encoded::default());
            }
            let frames = self.close_block(block);
            self.queue.pop_front();
            self.blocks.remove(&block);
            if !frames.is_empty() {
                return Ok(Encoded::new(frames, false));
            }
        }
        if self.finished && !self.terminal_emitted {
            self.emit_terminal()
        } else {
            Ok(Encoded::default())
        }
    }

    fn emit_terminal(&mut self) -> Result<Encoded, AdapterError> {
        let finish = self.finish.ok_or_else(|| {
            AdapterError::new("source stream ended without a stop reason for anthropic-messages")
        })?;
        let mut frames = self.ensure_started()?;
        let stop_sequence = self
            .stop_sequence
            .as_deref()
            .filter(|s| !s.is_empty())
            .map_or(Value::Null, |s| Value::String(s.to_string()));
        frames.push(self.event(
            "message_delta",
            json!({
                "type": "message_delta",
                "delta": {
                    "stop_reason": finish.messages_reason(self.stop_sequence.as_deref()),
                    "stop_sequence": stop_sequence,
                },
                "usage": messages_usage(self.usage),
            }),
        ));
        frames.push(self.event("message_stop", json!({"type": "message_stop"})));
        self.terminal_emitted = true;
        Ok(Encoded::terminal(frames))
    }

    fn drain(&mut self) -> Result<Encoded, AdapterError> {
        self.flush_head()
    }

    fn set_opaque(&mut self, block: BlockId, data: String) -> Result<Encoded, AdapterError> {
        self.ensure_block(block, BlockKind::Thinking)?;
        let is_head = self.queue.front() == Some(&block);
        {
            let state = self.block(block)?;
            if state.opaque.is_some() {
                return Err(AdapterError::new("sealed reasoning block started twice"));
            }
            if state.ended {
                return Err(AdapterError::new(
                    "sealed reasoning arrived after its block ended",
                ));
            }
            if state.open || !state.segments.is_empty() {
                return Err(AdapterError::new(
                    "sealed reasoning cannot follow streaming deltas",
                ));
            }
        }
        if is_head {
            self.block(block)?.opaque = Some(data);
            self.flush_head()
        } else {
            let charge = data.len().saturating_add(INTERLEAVE_FRAGMENT_OVERHEAD);
            self.reserve_budget(charge)?;
            let state = self.block(block)?;
            state.payload_reserved = state.payload_reserved.saturating_add(charge);
            state.opaque = Some(data);
            Ok(Encoded::default())
        }
    }

    /// Emit the one fixed image notice as a complete text block. The source
    /// image has no Anthropic block shape, so the notice stands in for every
    /// image in this response.
    fn image_notice(&mut self, block: BlockId) -> Result<Encoded, AdapterError> {
        if self.image_notice {
            return Ok(Encoded::default());
        }
        self.image_notice = true;
        self.create_block(block, BlockKind::Text, None)?;
        let first = self.push_segment(
            block,
            BlockKind::Text,
            BlockSegment::Text(OUTPUT_IMAGE_NOTICE.to_string()),
        )?;
        if let Some(state) = self.blocks.get_mut(&block) {
            state.ended = true;
        }
        let second = self.flush_head()?;
        let mut frames = first.frames;
        frames.extend(second.frames);
        Ok(Encoded::new(frames, true))
    }

    fn encode(&mut self, event: Event) -> Result<Encoded, AdapterError> {
        match event {
            Event::Start => {
                let frames = self.ensure_started()?;
                Ok(Encoded::new(frames, false))
            }
            Event::BlockStart { block, kind } => {
                self.ensure_block(block, kind)?;
                Ok(Encoded::default())
            }
            Event::Image { block, .. } => self.image_notice(block),
            Event::ToolNamespace { index, namespace } => {
                if !namespace.is_empty() {
                    self.native_tool_namespaces.insert(index);
                }
                Ok(Encoded::default())
            }
            Event::Text {
                block,
                text,
                signature,
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini text signatures cannot be represented in anthropic-messages",
                    ));
                }
                self.ensure_block(block, BlockKind::Text)?;
                self.push_segment(block, BlockKind::Text, BlockSegment::Text(text))
            }
            Event::Thinking { block, text } => {
                self.ensure_block(block, BlockKind::Thinking)?;
                self.push_segment(block, BlockKind::Thinking, BlockSegment::Thinking(text))
            }
            Event::Signature { block, signature } => {
                if self.from != Protocol::AnthropicMessages {
                    return Err(AdapterError::new(
                        "thinking signatures cannot be converted between protocols",
                    ));
                }
                self.ensure_block(block, BlockKind::Thinking)?;
                self.push_segment(
                    block,
                    BlockKind::Thinking,
                    BlockSegment::Signature(signature),
                )
            }
            Event::Opaque { block, data } => {
                if self.from != Protocol::AnthropicMessages {
                    return Err(AdapterError::new(
                        "sealed reasoning cannot be converted between protocols",
                    ));
                }
                self.set_opaque(block, data)
            }
            Event::ToolStart {
                block,
                index,
                id,
                name,
                signature,
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini tool signatures cannot be represented in anthropic-messages",
                    ));
                }
                let id = sanitize_anthropic_tool_id(&id);
                if !self.tool_ids.insert(id.clone()) {
                    return Err(AdapterError::new(
                        "anthropic-messages target cannot represent colliding tool ids",
                    ));
                }
                // A plain long-name alias from the selected attempt is
                // restored to its exact ordinary Messages spelling. A native
                // Responses namespace keeps the wire name exact; namespaced
                // and custom map records keep their existing behavior.
                let native_namespace = self.native_tool_namespaces.remove(&index);
                let name = if native_namespace {
                    name
                } else {
                    match self.tool_names.restore_plain(&name) {
                        Some(original) => original.to_string(),
                        None => name,
                    }
                };
                self.retained.reserve_item(&id)?;
                self.retained.reserve(name.len())?;
                self.attach_tool(block, id, name)?;
                self.flush_head()
            }
            Event::ToolArgs {
                block,
                index: _,
                text,
            } => {
                // Already-streamed and waiting arguments are bounded by the
                // per-stream waiting cap and the shared in-flight budget. They
                // are not retained encoder state, so the 16 MiB item-state
                // bound must not reject a configured 16-64 MiB waiting window.
                self.push_segment(block, BlockKind::Tool, BlockSegment::ToolArgs(text))
            }
            Event::BlockEnd { block } => {
                let Some(state) = self.blocks.get_mut(&block) else {
                    // An empty source block emitted no content and therefore
                    // never needed a target block.
                    return Ok(Encoded::default());
                };
                if state.ended {
                    return Err(AdapterError::new("source block ended twice"));
                }
                state.ended = true;
                self.flush_head()
            }
            // The assistant-message phase does not exist on the Messages wire.
            Event::Phase { .. } => Ok(Encoded::default()),
            Event::Usage(tokens) => {
                self.usage.merge(tokens);
                Ok(Encoded::default())
            }
            Event::Finish {
                finish,
                stop_sequence,
                input_transformations: _,
            } => {
                if self.finish.replace(finish).is_some() {
                    return Err(AdapterError::new(
                        "target anthropic-messages stream received two stop reasons",
                    ));
                }
                if let Some(sequence) = stop_sequence {
                    self.retained.reserve(sequence.len())?;
                    self.stop_sequence = Some(sequence);
                }
                if self
                    .queue
                    .any(|block| self.blocks.get(block).is_some_and(|state| !state.ended))
                {
                    return Err(AdapterError::new(
                        "source finish arrived before every interleaved block ended",
                    ));
                }
                Ok(Encoded::default())
            }
        }
    }

    fn finish(&mut self) -> Result<Encoded, AdapterError> {
        self.finish.ok_or_else(|| {
            AdapterError::new("source stream ended without a stop reason for anthropic-messages")
        })?;
        if self.blocks.values().any(|state| !state.ended) {
            return Err(AdapterError::new(
                "source stream ended with an open interleaved block",
            ));
        }
        self.finished = true;
        if self.queue.is_empty() {
            self.emit_terminal()
        } else {
            // Ended blocks still have bounded, reserved payload to emit. The
            // terminal frames are appended after that backlog by `drain`.
            Ok(Encoded::default())
        }
    }
}

impl Drop for MessagesEncoder {
    fn drop(&mut self) {
        // A stream may be dropped after a transport failure, a malformed
        // source frame or client cancellation. Every outstanding reservation,
        // including one detached into a not-yet-emitted step, must return to
        // the shared budget exactly once.
        self.release_all();
    }
}

/// Responses target. Output items are ordered, while function-call argument
/// deltas may arrive for any open item; the encoder keeps only the item state
/// needed for each terminal done event and the final response snapshot.
pub(crate) struct ResponsesEncoder {
    from: Protocol,
    model: String,
    id: String,
    created: i64,
    seq: u64,
    started: bool,
    outputs: Vec<Option<Value>>,
    /// A message value is boxed so a one-item map does not inline the retained
    /// page list and phase payload into a BTreeMap node; that node allocation
    /// lands on the first text event and would dominate its 2x output bound.
    messages: BTreeMap<BlockId, Box<ResponsesMessage>>,
    /// Output slot of every message already closed into `outputs`. A later
    /// phase update still reaches the terminal snapshot through this map.
    message_indices: BTreeMap<BlockId, usize>,
    /// Done records that are ready but not released yet. A native message waits
    /// for the genuine terminal so its phase can still change; a record behind
    /// it waits too, preserving output-slot order.
    ready_done: BTreeMap<usize, ResponsesDone>,
    /// First output slot whose `response.output_item.done` has not been sent.
    next_done: usize,
    /// A phase observed before its item's first content record. It is applied
    /// when that message opens.
    pending_phases: BTreeMap<BlockId, ResponsePhase>,
    reasonings: BTreeMap<BlockId, ResponsesReasoning>,
    tools: BTreeMap<usize, ResponsesTool>,
    tool_order: VecDeque<usize>,
    /// Native Responses namespaces observed before their tool starts. The
    /// Responses target restores them with the original name; other targets
    /// never install one. Keyed by the internal tool ordinal.
    pending_tool_namespaces: BTreeMap<usize, String>,
    close: Option<ResponsesClose>,
    sealed_after_close: Option<String>,
    finishing: bool,
    open_at_finish: VecDeque<(usize, BlockId, bool)>,
    usage: Tokens,
    finish: Option<Finish>,
    generated: usize,
    retained: Retained,
    tool_names: ToolNameMap,
    /// The fixed image notice is emitted once per response.
    image_notice: bool,
    /// Image items finish adjacent to their own added frame, even while an
    /// earlier item is still open. Their terminal done record is already sent,
    /// so `drain_ready_done` skips these slots.
    done_early: BTreeSet<usize>,
}

struct ResponsesClose {
    index: usize,
    kind: ResponsesCloseKind,
    phase: u8,
    semantic: bool,
}

#[derive(Clone, Copy)]
struct ResponsesDone {
    semantic: bool,
    /// A native message done record waits for the genuine terminal so the
    /// terminal snapshot's phase can still update it.
    terminal_only: bool,
}

#[derive(Clone, Copy)]
enum ResponsesCloseKind {
    Message,
    Reasoning,
    Tool,
}

struct ResponsesMessage {
    output_index: usize,
    id: String,
    /// Exact payload retained until the item closes. It is stored in fixed
    /// pages so a later delta cannot reallocate and copy the retained prefix;
    /// the pages are joined into one string only at the close, which needs a
    /// contiguous value for the done record and terminal snapshot. The ledger
    /// charges exact source bytes, so the retained bound is independent of
    /// source partitioning.
    text: RetainedText,
    phase: ResponsePhase,
}

struct ResponsesReasoning {
    output_index: usize,
    id: String,
    text: RetainedText,
    part_started: bool,
}

struct ResponsesTool {
    output_index: usize,
    item_id: String,
    call_id: String,
    name: String,
    /// Restored namespace metadata for a flattened namespace tool.
    namespace: Option<String>,
    args: String,
    /// True when this Chat function call exposed a Responses custom tool.
    custom: bool,
}

impl ResponsesEncoder {
    fn new(from: Protocol, public_model: &str, response_id: &str, tool_names: ToolNameMap) -> Self {
        Self {
            from,
            model: public_model.to_string(),
            id: if response_id.is_empty() {
                "resp_stream".to_string()
            } else {
                response_id.to_string()
            },
            created: now_seconds(),
            seq: 0,
            started: false,
            outputs: Vec::new(),
            messages: BTreeMap::new(),
            message_indices: BTreeMap::new(),
            ready_done: BTreeMap::new(),
            next_done: 0,
            pending_phases: BTreeMap::new(),
            reasonings: BTreeMap::new(),
            tools: BTreeMap::new(),
            tool_order: VecDeque::new(),
            pending_tool_namespaces: BTreeMap::new(),
            close: None,
            sealed_after_close: None,
            finishing: false,
            open_at_finish: VecDeque::new(),
            usage: Tokens::default(),
            finish: None,
            generated: 0,
            retained: Retained::default(),
            tool_names,
            image_notice: false,
            done_early: BTreeSet::new(),
        }
    }

    fn event(&mut self, kind: &str, fields: Value) -> Vec<u8> {
        let mut fields = fields;
        fields["type"] = json!(kind);
        fields["sequence_number"] = json!(self.seq);
        self.seq += 1;
        json_event(Some(kind), &fields)
    }

    fn text_delta_frame(seq: &mut u64, item_id: &str, output_index: usize, text: &str) -> Vec<u8> {
        const PREFIX: &[u8] =
            b"event: response.output_text.delta\ndata: {\"content_index\":0,\"delta\":";
        const ITEM_ID: &[u8] = b",\"item_id\":";
        const OUTPUT_INDEX: &[u8] = b",\"output_index\":";
        const SEQUENCE: &[u8] = b",\"sequence_number\":";
        const END: &[u8] = b",\"type\":\"response.output_text.delta\"}\n\n";
        let output_index = output_index as u64;
        let sequence = *seq;
        *seq += 1;
        let capacity = PREFIX.len()
            + json_string_len(text)
            + ITEM_ID.len()
            + json_string_len(item_id)
            + OUTPUT_INDEX.len()
            + decimal_len_u64(output_index)
            + SEQUENCE.len()
            + decimal_len_u64(sequence)
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(PREFIX);
        write_json_string(&mut out, text);
        out.extend_from_slice(ITEM_ID);
        write_json_string(&mut out, item_id);
        out.extend_from_slice(OUTPUT_INDEX);
        write_decimal(&mut out, output_index);
        out.extend_from_slice(SEQUENCE);
        write_decimal(&mut out, sequence);
        out.extend_from_slice(END);
        out
    }

    fn event_with_payload(
        seq: &mut u64,
        kind: &str,
        fields: &Value,
        payload: (&str, &Value),
    ) -> Vec<u8> {
        let event_type = json!(kind);
        let sequence = json!(*seq);
        *seq += 1;
        let mut object: BTreeMap<&str, &Value> = fields
            .as_object()
            .into_iter()
            .flatten()
            .map(|(key, value)| (key.as_str(), value))
            .collect();
        object.insert(payload.0, payload.1);
        object.insert("type", &event_type);
        object.insert("sequence_number", &sequence);
        json_event(Some(kind), &object)
    }

    fn snapshot(&self, status: &str, output: Value, extra: Map<String, Value>) -> Value {
        let mut map = Map::new();
        map.insert("id".to_string(), Value::String(self.id.clone()));
        map.insert("object".to_string(), Value::String("response".to_string()));
        map.insert("created_at".to_string(), json!(self.created));
        map.insert("status".to_string(), Value::String(status.to_string()));
        map.insert("model".to_string(), Value::String(self.model.clone()));
        map.insert("output".to_string(), output);
        for (key, value) in extra {
            map.insert(key, value);
        }
        Value::Object(map)
    }

    fn ensure_started(&mut self) -> Vec<Vec<u8>> {
        if self.started {
            return Vec::new();
        }
        self.started = true;
        // A text message adds its two open frames to this step immediately.
        let mut frames = Vec::with_capacity(4);
        frames.push(self.response_state_frame("response.created"));
        frames.push(self.response_state_frame("response.in_progress"));
        frames
    }

    fn response_state_frame(&mut self, kind: &'static str) -> Vec<u8> {
        const EVENT: &[u8] = b"event: ";
        const DATA: &[u8] = b"\ndata: {\"response\":{\"created_at\":";
        const ID: &[u8] = b",\"id\":";
        const MODEL: &[u8] = b",\"model\":";
        const SNAPSHOT_END: &[u8] =
            b",\"object\":\"response\",\"output\":[],\"status\":\"in_progress\"},\"sequence_number\":";
        const TYPE: &[u8] = b",\"type\":\"";
        const END: &[u8] = b"\"}\n\n";
        let sequence = self.seq;
        self.seq += 1;
        let capacity = EVENT.len()
            + kind.len()
            + DATA.len()
            + decimal_len_i64(self.created)
            + ID.len()
            + json_string_len(&self.id)
            + MODEL.len()
            + json_string_len(&self.model)
            + SNAPSHOT_END.len()
            + decimal_len_u64(sequence)
            + TYPE.len()
            + kind.len()
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(EVENT);
        out.extend_from_slice(kind.as_bytes());
        out.extend_from_slice(DATA);
        write_decimal_i64(&mut out, self.created);
        out.extend_from_slice(ID);
        write_json_string(&mut out, &self.id);
        out.extend_from_slice(MODEL);
        write_json_string(&mut out, &self.model);
        out.extend_from_slice(SNAPSHOT_END);
        write_decimal(&mut out, sequence);
        out.extend_from_slice(TYPE);
        out.extend_from_slice(kind.as_bytes());
        out.extend_from_slice(END);
        out
    }

    fn allocate_output(&mut self, id: &str) -> Result<usize, AdapterError> {
        self.retained.reserve_item(id)?;
        let index = self.outputs.len();
        self.outputs.push(None);
        Ok(index)
    }

    fn open_message(&mut self, block: BlockId) -> Result<Vec<Vec<u8>>, AdapterError> {
        if self.messages.contains_key(&block) {
            return Ok(Vec::new());
        }
        self.generated += 1;
        let id = format!("msg_{}", self.generated);
        let output_index = self.allocate_output(&id)?;
        let item_id = id.clone();
        let phase = self.pending_phases.remove(&block).unwrap_or_default();
        self.messages.insert(
            block,
            Box::new(ResponsesMessage {
                output_index,
                id,
                text: RetainedText::default(),
                phase: phase.clone(),
            }),
        );
        Ok(vec![
            self.item_added_frame(output_index, &item_id, &phase),
            self.content_part_added_frame(output_index, &item_id),
        ])
    }

    fn item_added_frame(
        &mut self,
        output_index: usize,
        item_id: &str,
        phase: &ResponsePhase,
    ) -> Vec<u8> {
        const EVENT: &[u8] =
            b"event: response.output_item.added\ndata: {\"item\":{\"content\":[],\"id\":";
        const PHASE: &[u8] = b",\"phase\":";
        const ROLE: &[u8] = b",\"role\":\"assistant\",\"status\":\"in_progress\",\"type\":\"message\"},\"output_index\":";
        const SEQUENCE: &[u8] = b",\"sequence_number\":";
        const END: &[u8] = b",\"type\":\"response.output_item.added\"}\n\n";
        let output_index = output_index as u64;
        let sequence = self.seq;
        self.seq += 1;
        let phase_len = if phase.present {
            PHASE.len()
                + if phase.null {
                    4
                } else {
                    json_string_len(&phase.value)
                }
        } else {
            0
        };
        let capacity = EVENT.len()
            + json_string_len(item_id)
            + phase_len
            + ROLE.len()
            + decimal_len_u64(output_index)
            + SEQUENCE.len()
            + decimal_len_u64(sequence)
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(EVENT);
        write_json_string(&mut out, item_id);
        if phase.present {
            out.extend_from_slice(PHASE);
            if phase.null {
                out.extend_from_slice(b"null");
            } else {
                write_json_string(&mut out, &phase.value);
            }
        }
        out.extend_from_slice(ROLE);
        write_decimal(&mut out, output_index);
        out.extend_from_slice(SEQUENCE);
        write_decimal(&mut out, sequence);
        out.extend_from_slice(END);
        out
    }

    fn content_part_added_frame(&mut self, output_index: usize, item_id: &str) -> Vec<u8> {
        const EVENT: &[u8] =
            b"event: response.content_part.added\ndata: {\"content_index\":0,\"item_id\":";
        const INDEX: &[u8] = b",\"output_index\":";
        const PART: &[u8] = b",\"part\":{\"annotations\":[],\"text\":\"\",\"type\":\"output_text\"},\"sequence_number\":";
        const END: &[u8] = b",\"type\":\"response.content_part.added\"}\n\n";
        let output_index = output_index as u64;
        let sequence = self.seq;
        self.seq += 1;
        let capacity = EVENT.len()
            + json_string_len(item_id)
            + INDEX.len()
            + decimal_len_u64(output_index)
            + PART.len()
            + decimal_len_u64(sequence)
            + END.len();
        let mut out = Vec::with_capacity(capacity);
        out.extend_from_slice(EVENT);
        write_json_string(&mut out, item_id);
        out.extend_from_slice(INDEX);
        write_decimal(&mut out, output_index);
        out.extend_from_slice(PART);
        write_decimal(&mut out, sequence);
        out.extend_from_slice(END);
        out
    }

    fn open_reasoning(&mut self, block: BlockId) -> Result<Vec<Vec<u8>>, AdapterError> {
        if self.reasonings.contains_key(&block) {
            return Ok(Vec::new());
        }
        self.generated += 1;
        let id = format!("rs_{}", self.generated);
        let output_index = self.allocate_output(&id)?;
        let item_id = id.clone();
        self.reasonings.insert(
            block,
            ResponsesReasoning {
                output_index,
                id,
                text: RetainedText::default(),
                part_started: false,
            },
        );
        Ok(vec![self.event(
            "response.output_item.added",
            json!({
                "output_index": output_index,
                "item": {"type": "reasoning", "id": item_id, "summary": []},
            }),
        )])
    }

    fn close_message(&mut self, block: BlockId, message: ResponsesMessage) -> Encoded {
        let semantic = !message.text.is_empty();
        let ResponsesMessage {
            output_index,
            id,
            text,
            phase,
        } = message;
        self.message_indices.insert(block, output_index);
        let mut item = json!({
            "type": "message",
            "id": id,
            "status": "completed",
            "role": "assistant",
            "content": [{"type": "output_text", "annotations": []}],
        });
        item["content"][0]["text"] = Value::String(text.into_string());
        set_responses_phase(&mut item, &phase);
        self.begin_close(output_index, item, ResponsesCloseKind::Message, 0, semantic)
    }

    /// Apply a Responses assistant-message phase to the item it identifies.
    /// An item that has not opened yet keeps the value until its first content
    /// record. A closed item keeps its terminal snapshot entry authoritative;
    /// an already-serialized `output_item.done` frame is not rewritten.
    fn apply_phase(
        &mut self,
        block: BlockId,
        phase: ResponsePhase,
    ) -> Result<Encoded, AdapterError> {
        if let Some(message) = self.messages.get_mut(&block) {
            if message.phase != phase {
                self.retained
                    .reserve(phase.value.len().saturating_sub(message.phase.value.len()))?;
                message.phase = phase;
            }
            return Ok(Encoded::default());
        }
        if let Some(index) = self.message_indices.get(&block).copied() {
            let prior = self.outputs[index]
                .as_ref()
                .and_then(|item| item.get("phase"))
                .and_then(Value::as_str)
                .map_or(0, str::len);
            self.retained
                .reserve(phase.value.len().saturating_sub(prior))?;
            if let Some(item) = self.outputs[index].as_mut() {
                set_responses_phase(item, &phase);
            }
            return Ok(Encoded::default());
        }
        self.retained.reserve(phase.value.len())?;
        self.pending_phases.insert(block, phase);
        Ok(Encoded::default())
    }

    fn close_reasoning(&mut self, reasoning: ResponsesReasoning) -> Encoded {
        let semantic = !reasoning.text.is_empty();
        let mut item = json!({
            "type": "reasoning",
            "id": reasoning.id,
            "summary": [],
        });
        if reasoning.part_started {
            let mut part = json!({"type": "summary_text"});
            part["text"] = Value::String(reasoning.text.into_string());
            item["summary"] = Value::Array(vec![part]);
        }
        self.begin_close(
            reasoning.output_index,
            item,
            ResponsesCloseKind::Reasoning,
            if reasoning.part_started { 0 } else { 2 },
            semantic,
        )
    }

    fn begin_close(
        &mut self,
        index: usize,
        item: Value,
        kind: ResponsesCloseKind,
        phase: u8,
        semantic: bool,
    ) -> Encoded {
        debug_assert!(self.close.is_none());
        self.outputs[index] = Some(item);
        self.close = Some(ResponsesClose {
            index,
            kind,
            phase,
            semantic,
        });
        // A done record may be staged without an immediate frame: a native
        // message waits for the genuine terminal, and a later item waits
        // behind an earlier not-yet-released slot. The staged state lives in
        // `ready_done`; the close itself made non-emitting progress.
        self.drain_close().unwrap_or_default()
    }

    /// Format at most one copy of an item's potentially large payload per
    /// pull, borrowing it from the item retained for the terminal snapshot.
    fn drain_close(&mut self) -> Option<Encoded> {
        let mut close = self.close.take()?;
        let index = close.index;
        // A native message's done record is withheld until the genuine
        // terminal. The terminal snapshot is authoritative for its phase, so
        // the record must not be serialized before that snapshot is decoded.
        // Go emits it at end(), just before the terminal, and never invents it
        // for an aborted or truncated source. Any later done record waits
        // behind it so item closes keep their output-slot order.
        if close.phase == 2 {
            return self.stage_done(
                index,
                close.semantic,
                self.from == Protocol::OpenAiResponses
                    && matches!(close.kind, ResponsesCloseKind::Message),
            );
        }
        let item = self.outputs[index]
            .as_ref()
            .expect("staged close owns an item");
        let (kind, fields, payload) = match (close.kind, close.phase) {
            (ResponsesCloseKind::Tool, _) => (
                "response.function_call_arguments.done",
                json!({"item_id": item["id"], "output_index": index}),
                ("arguments", &item["arguments"]),
            ),
            (ResponsesCloseKind::Message, phase) => {
                let part = &item["content"][0];
                let fields =
                    json!({"item_id": item["id"], "output_index": index, "content_index": 0});
                if phase == 0 {
                    ("response.output_text.done", fields, ("text", &part["text"]))
                } else {
                    ("response.content_part.done", fields, ("part", part))
                }
            }
            (ResponsesCloseKind::Reasoning, phase) => {
                let part = &item["summary"][0];
                let fields =
                    json!({"item_id": item["id"], "output_index": index, "summary_index": 0});
                if phase == 0 {
                    (
                        "response.reasoning_summary_text.done",
                        fields,
                        ("text", &part["text"]),
                    )
                } else {
                    (
                        "response.reasoning_summary_part.done",
                        fields,
                        ("part", part),
                    )
                }
            }
        };
        let frame = Self::event_with_payload(&mut self.seq, kind, &fields, payload);
        let semantic = close.semantic;
        if close.phase < 2 {
            close.phase += 1;
            self.close = Some(close);
        }
        Some(Encoded::one(frame, semantic))
    }

    /// Go's Responses target accepts thinking only from its own protocol or a
    /// source that does not declare a foreign origin. Gemini declares one, and
    /// rejects the item before its first frame is opened.
    fn check(&self, event: &Event) -> Result<(), AdapterError> {
        if let Event::Phase { phase, .. } = event {
            if !phase.present {
                return Err(AdapterError::new(
                    "openai-responses phase update is incomplete",
                ));
            }
        }
        if self.from == Protocol::Gemini
            && matches!(
                event,
                Event::BlockStart {
                    kind: BlockKind::Thinking,
                    ..
                } | Event::Thinking { .. }
            )
        {
            return Err(AdapterError::unsupported(
                "foreign thinking cannot be represented in openai-responses",
            ));
        }
        Ok(())
    }

    fn emit_sealed_reasoning(
        &mut self,
        data: String,
        frames: &mut Vec<Vec<u8>>,
    ) -> Result<(), AdapterError> {
        self.generated += 1;
        let id = format!("rs_{}", self.generated);
        self.retained.reserve(data.len())?;
        let index = self.allocate_output(&id)?;
        let mut item = json!({
            "type": "reasoning",
            "id": id,
            "summary": [],
        });
        item["encrypted_content"] = Value::String(data);
        frames.push(self.event(
            "response.output_item.added",
            json!({
                "output_index": index,
                "item": {
                    "type": "reasoning",
                    "id": item["id"],
                    "summary": [],
                },
            }),
        ));
        self.outputs[index] = Some(item);
        if let Some(done) = self.stage_done(index, true, false) {
            frames.extend(done.frames);
        }
        Ok(())
    }

    fn encode(&mut self, event: Event) -> Result<Encoded, AdapterError> {
        match event {
            Event::Start => Ok(Encoded::default()),
            Event::BlockStart { block, kind } => {
                let mut frames = self.ensure_started();
                match kind {
                    BlockKind::Text => frames.extend(self.open_message(block)?),
                    BlockKind::Thinking => frames.extend(self.open_reasoning(block)?),
                    // Tool blocks have their own start event carrying identity.
                    BlockKind::Tool => {}
                }
                // A FIFO placeholder is not content: it must not commit the
                // response before any real delta arrives.
                Ok(Encoded::new(frames, false))
            }
            Event::Text {
                block,
                text,
                signature,
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini text signatures cannot be represented in openai-responses",
                    ));
                }
                // Steady delta: the item is already open, so this step owns
                // exactly one frame. Allocate that batch at its exact size
                // instead of growing a generic frame vector from capacity four.
                if self.started && !text.is_empty() {
                    if let Some(message) = self.messages.get_mut(&block) {
                        self.retained.reserve(text.len())?;
                        let frame = Self::text_delta_frame(
                            &mut self.seq,
                            &message.id,
                            message.output_index,
                            &text,
                        );
                        message.text.push_str(&text);
                        return Ok(Encoded::one(frame, true));
                    }
                }
                let mut frames = self.ensure_started();
                if !self.messages.contains_key(&block) {
                    frames.extend(self.open_message(block)?);
                }
                let mut semantic = false;
                if !text.is_empty() {
                    // Charge the exact payload: the retained ceiling must not
                    // depend on how the source partitioned its text deltas.
                    self.retained.reserve(text.len())?;
                    let message = self.messages.get_mut(&block).ok_or_else(|| {
                        AdapterError::new("openai-responses message state disappeared")
                    })?;
                    let frame = Self::text_delta_frame(
                        &mut self.seq,
                        &message.id,
                        message.output_index,
                        &text,
                    );
                    message.text.push_str(&text);
                    frames.push(frame);
                    semantic = true;
                }
                Ok(Encoded::new(frames, semantic))
            }
            Event::Thinking { block, text } => {
                if self.started && !text.is_empty() {
                    if let Some(reasoning) = self.reasonings.get_mut(&block) {
                        if reasoning.part_started {
                            self.retained.reserve(text.len())?;
                            let item_id = reasoning.id.clone();
                            let output_index = reasoning.output_index;
                            reasoning.text.push_str(&text);
                            let frame = self.event(
                                "response.reasoning_summary_text.delta",
                                json!({
                                    "item_id": item_id,
                                    "output_index": output_index,
                                    "summary_index": 0,
                                    "delta": text,
                                }),
                            );
                            return Ok(Encoded::one(frame, true));
                        }
                    }
                }
                let mut frames = self.ensure_started();
                if !self.reasonings.contains_key(&block) {
                    frames.extend(self.open_reasoning(block)?);
                }
                let mut semantic = false;
                if !text.is_empty() {
                    self.retained.reserve(text.len())?;
                    let (part_was_started, item_id, output_index) = {
                        let reasoning = self.reasonings.get_mut(&block).ok_or_else(|| {
                            AdapterError::new("openai-responses reasoning state disappeared")
                        })?;
                        let started = reasoning.part_started;
                        reasoning.part_started = true;
                        reasoning.text.push_str(&text);
                        (started, reasoning.id.clone(), reasoning.output_index)
                    };
                    if !part_was_started {
                        frames.push(self.event(
                            "response.reasoning_summary_part.added",
                            json!({
                                "item_id": item_id,
                                "output_index": output_index,
                                "summary_index": 0,
                                "part": {"type": "summary_text", "text": ""},
                            }),
                        ));
                    }
                    frames.push(self.event(
                        "response.reasoning_summary_text.delta",
                        json!({
                            "item_id": item_id,
                            "output_index": output_index,
                            "summary_index": 0,
                            "delta": text,
                        }),
                    ));
                    semantic = true;
                }
                Ok(Encoded::new(frames, semantic))
            }
            Event::Signature { .. } => Err(AdapterError::new(
                "thinking signatures cannot be represented in openai-responses",
            )),
            Event::Opaque { block, data } => {
                if self.from != Protocol::OpenAiResponses {
                    return Err(AdapterError::new(
                        "sealed reasoning cannot be represented in openai-responses",
                    ));
                }
                // Same-protocol Responses: a sealed reasoning item has no
                // streaming delta. Reuse an empty placeholder so its FIFO
                // output index is preserved; otherwise emit a standalone item.
                let mut frames = self.ensure_started();
                if let Some(reasoning) = self.reasonings.remove(&block) {
                    if reasoning.text.is_empty() && !reasoning.part_started {
                        self.retained.reserve(data.len())?;
                        let mut item = json!({
                            "type": "reasoning",
                            "id": reasoning.id,
                            "summary": [],
                        });
                        item["encrypted_content"] = Value::String(data);
                        self.outputs[reasoning.output_index] = Some(item);
                        if let Some(done) = self.stage_done(reasoning.output_index, true, false) {
                            frames.extend(done.frames);
                        }
                    } else {
                        let closed = self.close_reasoning(reasoning);
                        frames.extend(closed.frames);
                        self.sealed_after_close = Some(data);
                    }
                } else {
                    self.emit_sealed_reasoning(data, &mut frames)?;
                }
                Ok(Encoded::new(frames, true))
            }
            Event::Image {
                block,
                media_type,
                data,
                ..
            } => {
                let mut frames = self.ensure_started();
                if !data.is_empty() {
                    self.generated += 1;
                    let id = format!("ig_{}", self.generated);
                    self.retained
                        .reserve(data.len().saturating_add(media_type.len()))?;
                    let output_index = self.allocate_output(&id)?;
                    frames.push(self.event(
                        "response.output_item.added",
                        json!({
                            "output_index": output_index,
                            "item": {
                                "type": "image_generation_call",
                                "id": id,
                                "status": "in_progress",
                            },
                        }),
                    ));
                    let item = json!({
                        "type": "image_generation_call",
                        "id": id,
                        "status": "completed",
                        "result": data,
                    });
                    self.outputs[output_index] = Some(item.clone());
                    // The image is complete as soon as it arrives. Emit its
                    // done record next instead of holding it behind an open
                    // tool/message slot.
                    frames.push(self.event(
                        "response.output_item.done",
                        json!({"output_index": output_index, "item": item}),
                    ));
                    self.done_early.insert(output_index);
                    while self.done_early.remove(&self.next_done) {
                        self.next_done = self.next_done.saturating_add(1);
                    }
                } else if !self.image_notice {
                    // A reference or an unsupported inline format is the fixed
                    // notice; the source URL and payload never reach the wire.
                    self.image_notice = true;
                    frames.extend(self.open_message(block)?);
                    self.retained.reserve(OUTPUT_IMAGE_NOTICE.len())?;
                    let (item_id, output_index) = {
                        let message = self.messages.get_mut(&block).ok_or_else(|| {
                            AdapterError::new("openai-responses image notice state disappeared")
                        })?;
                        message.text.push_str(OUTPUT_IMAGE_NOTICE);
                        (message.id.clone(), message.output_index)
                    };
                    frames.push(Self::text_delta_frame(
                        &mut self.seq,
                        &item_id,
                        output_index,
                        OUTPUT_IMAGE_NOTICE,
                    ));
                    if let Some(message) = self.messages.remove(&block) {
                        let closed = self.close_message(block, *message);
                        frames.extend(closed.frames);
                    }
                }
                Ok(Encoded::new(frames, true))
            }
            Event::ToolNamespace { index, namespace } => {
                self.apply_tool_namespace(index, namespace)?;
                Ok(Encoded::default())
            }
            Event::ToolStart {
                block: _,
                index,
                id,
                name,
                signature,
                ..
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini tool signatures cannot be represented in openai-responses",
                    ));
                }
                // Keep an earlier text/reasoning placeholder open: a delayed
                // delta for it must keep its original output index.
                let mut frames = self.ensure_started();
                self.generated += 1;
                let item_id = format!("fc_{}", self.generated);
                let call_id = if id.is_empty() {
                    format!("call_{}", self.generated)
                } else {
                    id
                };
                // A native Responses namespace arrived ahead of this start and
                // wins over the attempt map. Otherwise a selected-attempt map
                // restores the namespace/original name or the custom kind; an
                // ordinary or unknown name moves through unchanged.
                let pending_namespace = self.pending_tool_namespaces.remove(&index);
                let native_namespace = pending_namespace.is_some();
                let custom = if pending_namespace.is_none() {
                    self.tool_names.restore_custom(&name)
                } else {
                    None
                };
                let restored = if pending_namespace.is_none() && custom.is_none() {
                    self.tool_names.restore(&name).map(|(namespace, name)| {
                        (
                            (!namespace.is_empty()).then(|| namespace.to_string()),
                            name.to_string(),
                        )
                    })
                } else {
                    None
                };
                let (namespace, restored_name, custom) = match (pending_namespace, custom, restored)
                {
                    (Some(namespace), _, _) => (Some(namespace), name, false),
                    (None, Some((namespace, name)), _) => (
                        (!namespace.is_empty()).then(|| namespace.to_string()),
                        name.to_string(),
                        true,
                    ),
                    (None, None, Some((namespace, restored))) => (namespace, restored, false),
                    (None, None, None) => (None, name, false),
                };
                let namespace_charge = if native_namespace {
                    0
                } else {
                    namespace.as_ref().map_or(0, String::len)
                };
                let item_id = if custom {
                    format!("ctc_{}", self.generated)
                } else {
                    item_id
                };
                self.retained
                    .reserve(call_id.len() + restored_name.len() + namespace_charge)?;
                let output_index = self.allocate_output(&item_id)?;
                let item_type = if custom {
                    "custom_tool_call"
                } else {
                    "function_call"
                };
                let mut item = json!({
                    "output_index": output_index,
                    "item": {
                        "type": item_type,
                        "id": item_id,
                        "call_id": call_id,
                        "name": &restored_name,
                        "status": "in_progress",
                    },
                });
                if custom {
                    item["item"]["input"] = Value::String(String::new());
                } else {
                    item["item"]["arguments"] = Value::String(String::new());
                }
                if let Some(namespace) = &namespace {
                    item["item"]["namespace"] = Value::String(namespace.clone());
                }
                let tool = ResponsesTool {
                    output_index,
                    item_id: item_id.clone(),
                    call_id: call_id.clone(),
                    name: restored_name,
                    namespace,
                    args: String::new(),
                    custom,
                };
                self.tools.insert(index, tool);
                self.tool_order.push_back(index);
                frames.push(self.event("response.output_item.added", item));
                Ok(Encoded::new(frames, true))
            }
            Event::ToolArgs { index, text, .. } => {
                if !self.tools.contains_key(&index) {
                    return Err(AdapterError::new(
                        "tool arguments target an unknown openai-responses tool",
                    ));
                }
                self.retained.reserve(text.len())?;
                let tool = self.tools.get_mut(&index).ok_or_else(|| {
                    AdapterError::new("tool arguments target an unknown openai-responses tool")
                })?;
                tool.args.push_str(&text);
                if tool.custom {
                    // The Chat wrapper is decoded at completion, so one custom
                    // input delta and done frame are emitted with the item.
                    return Ok(Encoded::default());
                }
                let item_id = tool.item_id.clone();
                let output_index = tool.output_index;
                Ok(Encoded::new(
                    vec![self.event(
                        "response.function_call_arguments.delta",
                        json!({
                            "item_id": item_id,
                            "output_index": output_index,
                            "delta": text,
                        }),
                    )],
                    !text.is_empty(),
                ))
            }
            Event::BlockEnd { block } => {
                if let Some(message) = self.messages.remove(&block) {
                    Ok(self.close_message(block, *message))
                } else if let Some(reasoning) = self.reasonings.remove(&block) {
                    Ok(self.close_reasoning(reasoning))
                } else {
                    Ok(Encoded::default())
                }
            }
            Event::Phase { block, phase } => self.apply_phase(block, phase),
            Event::Usage(tokens) => {
                self.usage.merge(tokens);
                Ok(Encoded::default())
            }
            Event::Finish {
                finish,
                stop_sequence: _,
                input_transformations: _,
            } => {
                if self.finish.replace(finish).is_some() {
                    return Err(AdapterError::new(
                        "target openai-responses stream received two finish reasons",
                    ));
                }
                Ok(Encoded::default())
            }
        }
    }

    /// Install one native Responses namespace on the tool ordinal it belongs
    /// to. A tool that already started keeps its added frame; its done record
    /// and final snapshot receive the update. The first namespace for a tool
    /// that has not started is held until its start record.
    fn apply_tool_namespace(
        &mut self,
        index: usize,
        namespace: String,
    ) -> Result<(), AdapterError> {
        if !self.tools.contains_key(&index) {
            self.retained.reserve(namespace.len())?;
            self.pending_tool_namespaces.insert(index, namespace);
            return Ok(());
        }
        let tool = self
            .tools
            .get(&index)
            .ok_or_else(|| AdapterError::new("tool namespace target disappeared"))?;
        let same = tool.namespace.as_deref() == Some(namespace.as_str());
        let prior = tool.namespace.as_ref().map_or(0, String::len);
        let output_index = tool.output_index;
        if same {
            return Ok(());
        }
        self.retained
            .reserve(namespace.len().saturating_sub(prior))?;
        if let Some(item) = self.outputs.get_mut(output_index).and_then(Option::as_mut) {
            item["namespace"] = Value::String(namespace.clone());
        }
        if let Some(tool) = self.tools.get_mut(&index) {
            tool.namespace = Some(namespace);
        }
        Ok(())
    }

    fn close_tool(&mut self, tool: ResponsesTool) -> Result<Encoded, AdapterError> {
        if tool.custom {
            let input = Self::custom_tool_input(&tool.args)?;
            let output_index = tool.output_index;
            let item_id = tool.item_id.clone();
            let mut frames = vec![
                self.event(
                    "response.custom_tool_call_input.delta",
                    json!({
                        "item_id": item_id,
                        "output_index": output_index,
                        "delta": input,
                    }),
                ),
                self.event(
                    "response.custom_tool_call_input.done",
                    json!({
                        "item_id": tool.item_id,
                        "output_index": output_index,
                        "input": input,
                    }),
                ),
            ];
            let mut item = json!({
                "type": "custom_tool_call",
                "status": "completed",
                "id": tool.item_id,
                "call_id": tool.call_id,
                "name": tool.name,
                "input": input,
            });
            if let Some(namespace) = tool.namespace {
                item["namespace"] = Value::String(namespace);
            }
            self.outputs[output_index] = Some(item);
            if let Some(done) = self.stage_done(output_index, true, false) {
                frames.extend(done.frames);
            }
            return Ok(Encoded::new(frames, true));
        }
        let mut item = json!({
            "type": "function_call",
            "status": "completed",
        });
        item["id"] = Value::String(tool.item_id);
        item["call_id"] = Value::String(tool.call_id);
        item["name"] = Value::String(tool.name);
        if let Some(namespace) = tool.namespace {
            item["namespace"] = Value::String(namespace);
        }
        item["arguments"] = Value::String(tool.args);
        Ok(self.begin_close(tool.output_index, item, ResponsesCloseKind::Tool, 1, true))
    }

    /// Decode the fixed Chat wrapper a Responses custom tool exposes. Invalid JSON
    /// and a missing or non-string input follow the ordinary malformed tool
    /// argument failure.
    fn custom_tool_input(args: &str) -> Result<String, AdapterError> {
        let value: Value = serde_json::from_str(args)
            .map_err(|_| AdapterError::new("custom tool call arguments must be one JSON object"))?;
        value
            .as_object()
            .and_then(|object| object.get("input"))
            .and_then(Value::as_str)
            .map(str::to_owned)
            .ok_or_else(|| AdapterError::new("custom tool call input must be a string"))
    }

    fn finish(&mut self) -> Result<Encoded, AdapterError> {
        self.finish.ok_or_else(|| {
            AdapterError::new("source stream ended without a finish reason for openai-responses")
        })?;
        self.finishing = true;
        let mut open: Vec<(usize, BlockId, bool)> = self
            .messages
            .iter()
            .map(|(block, message)| (message.output_index, *block, false))
            .chain(
                self.reasonings
                    .iter()
                    .map(|(block, reasoning)| (reasoning.output_index, *block, true)),
            )
            .collect();
        open.sort_by_key(|(output_index, _, _)| *output_index);
        self.open_at_finish = open.into();
        let frames = self.ensure_started();
        if frames.is_empty() {
            self.drain()
        } else {
            Ok(Encoded::new(frames, false))
        }
    }

    fn drain(&mut self) -> Result<Encoded, AdapterError> {
        if let Some(step) = self.drain_close() {
            return Ok(step);
        }
        if let Some(data) = self.sealed_after_close.take() {
            let mut frames = Vec::new();
            self.emit_sealed_reasoning(data, &mut frames)?;
            return Ok(Encoded::new(frames, true));
        }
        // A close may have made an earlier queued done record ready. Release
        // it before the stream waits for more source input.
        if let Some(step) = self.drain_ready_done() {
            return Ok(step);
        }
        if !self.finishing {
            return Ok(Encoded::default());
        }
        while let Some((_, block, reasoning)) = self.open_at_finish.pop_front() {
            if reasoning {
                if let Some(reasoning) = self.reasonings.remove(&block) {
                    let step = self.close_reasoning(reasoning);
                    // Empty reasoning can stage a done record without emitting it.
                    // Keep consuming the queue, which is capped by MAX_RETAINED_ITEMS.
                    if !step.frames.is_empty() {
                        return Ok(step);
                    }
                }
            } else if let Some(message) = self.messages.remove(&block) {
                return Ok(self.close_message(block, *message));
            }
        }
        while let Some(index) = self.tool_order.pop_front() {
            if let Some(tool) = self.tools.remove(&index) {
                return self.close_tool(tool);
            }
        }
        if let Some(step) = self.drain_ready_done() {
            return Ok(step);
        }
        self.finishing = false;
        self.emit_terminal()
    }

    /// Stage one ready item close and release it only when every earlier
    /// output slot has already emitted its done record. Native message slots
    /// additionally wait for `finish`, after the terminal snapshot has updated
    /// their phase.
    fn stage_done(&mut self, index: usize, semantic: bool, terminal_only: bool) -> Option<Encoded> {
        self.ready_done.insert(
            index,
            ResponsesDone {
                semantic,
                terminal_only,
            },
        );
        self.drain_ready_done()
    }

    /// Emit one ready done record in output-slot order. A slot after a pending
    /// earlier close stays withheld; a native message stays withheld until the
    /// genuine terminal, which is when its phase becomes final.
    fn drain_ready_done(&mut self) -> Option<Encoded> {
        while self.done_early.remove(&self.next_done) {
            self.next_done = self.next_done.saturating_add(1);
        }
        let done = *self.ready_done.get(&self.next_done)?;
        if done.terminal_only && !self.finishing {
            return None;
        }
        // End() finishes every open item and tool first, then releases the
        // withheld done records in output-slot order. Keep that boundary even
        // though the shared encoder closes each item as it is pulled.
        if self.finishing
            && (self.close.is_some()
                || !self.open_at_finish.is_empty()
                || !self.tool_order.is_empty())
        {
            return None;
        }
        self.ready_done.remove(&self.next_done);
        let index = self.next_done;
        self.next_done = self.next_done.saturating_add(1);
        let item = self.outputs[index]
            .as_ref()
            .expect("ready done owns an item");
        let frame = Self::event_with_payload(
            &mut self.seq,
            "response.output_item.done",
            &json!({"output_index": index}),
            ("item", item),
        );
        Some(Encoded::one(frame, done.semantic))
    }

    fn emit_terminal(&mut self) -> Result<Encoded, AdapterError> {
        let finish = self.finish.expect("finish accepted before terminal drain");
        while self.done_early.remove(&self.next_done) {
            self.next_done = self.next_done.saturating_add(1);
        }
        if !self.ready_done.is_empty() || self.next_done != self.outputs.len() {
            return Err(AdapterError::new(
                "openai-responses output item was not completed",
            ));
        }
        let mut output = Vec::with_capacity(self.outputs.len());
        // Move the retained items into the final snapshot. Cloning here would
        // briefly double every byte of bounded stream state at completion.
        for item in std::mem::take(&mut self.outputs) {
            output.push(item.ok_or_else(|| {
                AdapterError::new("openai-responses output item was not completed")
            })?);
        }
        let output = Value::Array(output);
        let (status, reason) = responses_status(finish);
        let mut extra = Map::new();
        extra.insert(
            "incomplete_details".to_string(),
            reason.map_or(Value::Null, |reason| json!({"reason": reason})),
        );
        extra.insert("error".to_string(), Value::Null);
        if !self.usage.is_empty() {
            extra.insert("usage".to_string(), responses_usage(self.usage));
        }
        let response = self.snapshot(status, output, extra);
        let kind = if status == "incomplete" {
            "response.incomplete"
        } else {
            "response.completed"
        };
        Ok(Encoded::terminal(vec![Self::event_with_payload(
            &mut self.seq,
            kind,
            &Value::Null,
            ("response", &response),
        )]))
    }

    fn abort(&mut self) {
        self.outputs = Vec::new();
        self.messages.clear();
        self.message_indices.clear();
        self.ready_done.clear();
        self.next_done = 0;
        self.reasonings.clear();
        self.tools.clear();
        self.tool_order = VecDeque::new();
        self.pending_tool_namespaces.clear();
        self.close = None;
        self.sealed_after_close = None;
        self.finishing = false;
        self.open_at_finish = VecDeque::new();
        self.image_notice = false;
        self.done_early.clear();
    }
}

// ---------------------------------------------------------------------------
// Gemini and Ollama target encoders
// ---------------------------------------------------------------------------

struct StreamCall {
    index: usize,
    id: String,
    name: String,
    args: String,
    signature: Option<String>,
}

pub(crate) struct GeminiEncoder {
    from: Protocol,
    model: String,
    id: String,
    started: bool,
    usage: Tokens,
    finish: Option<Finish>,
    calls: Vec<StreamCall>,
    closed: BTreeSet<usize>,
    retained: Retained,
}

impl GeminiEncoder {
    fn new(from: Protocol, public_model: &str, response_id: &str) -> Self {
        Self {
            from,
            model: public_model.to_string(),
            id: if response_id.is_empty() {
                "gemini_stream".into()
            } else {
                response_id.to_string()
            },
            started: false,
            usage: Tokens::default(),
            finish: None,
            calls: Vec::new(),
            closed: BTreeSet::new(),
            retained: Retained::default(),
        }
    }

    fn chunk(
        &self,
        parts: Vec<Value>,
        finish: Option<&str>,
        final_frame: bool,
    ) -> Result<Vec<u8>, AdapterError> {
        let mut candidate = Map::new();
        candidate.insert("content".into(), json!({"role": "model", "parts": parts}));
        if let Some(reason) = finish {
            candidate.insert("finishReason".into(), Value::String(reason.into()));
        }
        candidate.insert("index".into(), Value::from(0));
        let mut body = Map::new();
        body.insert(
            "candidates".into(),
            Value::Array(vec![Value::Object(candidate)]),
        );
        if final_frame && !self.usage.is_empty() {
            body.insert("usageMetadata".into(), gemini_tokens(&self.usage));
        }
        if !self.model.is_empty() {
            body.insert("modelVersion".into(), Value::String(self.model.clone()));
        }
        if !self.id.is_empty() {
            body.insert("responseId".into(), Value::String(self.id.clone()));
        }
        let frame = json_event(None, &Value::Object(body));
        let line = frame
            .iter()
            .position(|byte| *byte == b'\n')
            .unwrap_or(frame.len());
        if line > MAX_SSE_LINE_BYTES {
            return Err(AdapterError::new(
                "gemini stream frame exceeds the reader line bound",
            ));
        }
        Ok(frame)
    }

    fn flush_calls(&mut self) -> Result<Vec<Vec<u8>>, AdapterError> {
        if self.calls.is_empty() {
            return Ok(Vec::new());
        }
        let mut parts = Vec::new();
        for call in std::mem::take(&mut self.calls) {
            let args = parse_call_arguments(&call.args)?;
            let mut function = Map::new();
            if !call.id.is_empty() {
                function.insert("id".into(), Value::String(call.id.clone()));
            }
            function.insert("name".into(), Value::String(call.name.clone()));
            function.insert("args".into(), args);
            let mut part = json!({"functionCall": function});
            if let Some(signature) = call.signature {
                part["thoughtSignature"] = Value::String(signature);
            }
            parts.push(part);
            self.closed.insert(call.index);
        }
        Ok(vec![self.chunk(parts, None, false)?])
    }

    fn encode(&mut self, event: Event) -> Result<Encoded, AdapterError> {
        match event {
            Event::Start => {
                self.started = true;
                Ok(Encoded::default())
            }
            Event::BlockStart { .. } => Ok(Encoded::default()),
            Event::ToolNamespace { .. } => Ok(Encoded::default()),
            // Gemini output media is outside this slice.
            Event::Image { .. } => Ok(Encoded::default()),
            Event::BlockEnd { .. } => {
                // Go flushes buffered Gemini calls only at a native source part
                // boundary or at end(). Every other source has no block-end
                // event in the Go IR, so its call stays buffered until the next
                // content record; an upstream error after it emits no call.
                if self.from != Protocol::Gemini {
                    return Ok(Encoded::default());
                }
                let frames = self.flush_calls()?;
                if frames.is_empty() {
                    Ok(Encoded::default())
                } else {
                    Ok(Encoded::new(frames, true))
                }
            }
            Event::Text {
                text, signature, ..
            } => {
                let mut frames = self.flush_calls()?;
                let mut part = json!({"text": text});
                if let Some(signature) = signature {
                    part["thoughtSignature"] = Value::String(signature);
                }
                frames.push(self.chunk(vec![part], None, false)?);
                Ok(Encoded::new(frames, true))
            }
            Event::Thinking { text, .. } => {
                let mut frames = self.flush_calls()?;
                frames.push(self.chunk(
                    vec![json!({"text": text, "thought": true})],
                    None,
                    false,
                )?);
                Ok(Encoded::new(frames, true))
            }
            Event::Signature { signature, .. } => {
                let mut frames = self.flush_calls()?;
                frames.push(self.chunk(
                    vec![json!({"text": "", "thoughtSignature": signature})],
                    None,
                    false,
                )?);
                Ok(Encoded::new(frames, true))
            }
            Event::Opaque { .. } => Err(AdapterError::new(
                "sealed reasoning cannot be represented in gemini",
            )),
            // The assistant-message phase does not exist on the Gemini wire.
            Event::Phase { .. } => Ok(Encoded::default()),
            Event::ToolStart {
                index,
                id,
                name,
                signature,
                ..
            } => {
                if self.closed.contains(&index) || self.calls.iter().any(|call| call.index == index)
                {
                    return Err(AdapterError::new("gemini tool call started twice"));
                }
                self.retained.reserve_item(&id)?;
                self.retained.reserve(name.len())?;
                if let Some(signature) = &signature {
                    self.retained.reserve(signature.len())?;
                }
                self.calls.push(StreamCall {
                    index,
                    id,
                    name,
                    args: String::new(),
                    signature,
                });
                Ok(Encoded::default())
            }
            Event::ToolArgs { index, text, .. } => {
                if self.closed.contains(&index) {
                    return Err(AdapterError::new(
                        "gemini tool arguments followed a completed call",
                    ));
                }
                self.retained.reserve(text.len())?;
                let call = self
                    .calls
                    .iter_mut()
                    .find(|call| call.index == index)
                    .ok_or_else(|| AdapterError::new("gemini tool arguments had no start"))?;
                call.args.push_str(&text);
                Ok(Encoded::default())
            }
            Event::Usage(tokens) => {
                self.usage.merge(tokens);
                Ok(Encoded::default())
            }
            Event::Finish { finish, .. } => {
                if self.finish.replace(finish).is_some() {
                    return Err(AdapterError::new(
                        "gemini stream received two finish reasons",
                    ));
                }
                Ok(Encoded::default())
            }
        }
    }

    fn finish(&mut self) -> Result<Encoded, AdapterError> {
        if !self.started {
            return Err(AdapterError::new("gemini stream did not begin"));
        }
        let finish = self.finish.ok_or_else(|| {
            AdapterError::new("source stream ended without a finish reason for gemini")
        })?;
        let mut frames = self.flush_calls()?;
        frames.push(self.chunk(Vec::new(), Some(gemini_finish_reason(finish)), true)?);
        Ok(Encoded::terminal(frames))
    }
}

fn gemini_finish_reason(finish: Finish) -> &'static str {
    match finish {
        Finish::Length => "MAX_TOKENS",
        Finish::ContentFilter | Finish::Refusal => "SAFETY",
        Finish::Stop | Finish::ToolCalls => "STOP",
    }
}

fn gemini_tokens(tokens: &Tokens) -> Value {
    let mut out = Map::new();
    if let Some(input) = tokens.input {
        out.insert("promptTokenCount".into(), Value::from(input));
    }
    if let Some(output) = tokens.output {
        let reasoning = tokens.reasoning.unwrap_or(0);
        out.insert(
            "candidatesTokenCount".into(),
            Value::from(output.saturating_sub(reasoning)),
        );
    }
    if let Some(reasoning) = tokens.reasoning {
        out.insert("thoughtsTokenCount".into(), Value::from(reasoning));
    }
    if let Some(cached) = tokens.cached_read {
        out.insert("cachedContentTokenCount".into(), Value::from(cached));
    }
    if let (Some(input), Some(output)) = (tokens.input, tokens.output) {
        if let Some(total) = input.checked_add(output) {
            out.insert("totalTokenCount".into(), Value::from(total));
        }
    }
    Value::Object(out)
}

pub(crate) struct OllamaEncoder {
    model: String,
    started: bool,
    usage: Tokens,
    finish: Option<Finish>,
    calls: Vec<StreamCall>,
    closed: BTreeSet<usize>,
    retained: Retained,
}

impl OllamaEncoder {
    fn new(public_model: &str, _response_id: &str) -> Self {
        Self {
            model: public_model.to_string(),
            started: false,
            usage: Tokens::default(),
            finish: None,
            calls: Vec::new(),
            closed: BTreeSet::new(),
            retained: Retained::default(),
        }
    }

    fn line(&self, message: Value, done: bool) -> Result<Vec<u8>, AdapterError> {
        let mut value = Map::new();
        value.insert("model".into(), Value::String(self.model.clone()));
        value.insert("created_at".into(), Value::String(String::new()));
        value.insert("message".into(), message);
        value.insert("done".into(), Value::Bool(done));
        ndjson_line(&Value::Object(value))
    }

    fn flush_calls(&mut self) -> Result<Vec<Vec<u8>>, AdapterError> {
        if self.calls.is_empty() {
            return Ok(Vec::new());
        }
        let mut calls = Vec::new();
        for call in std::mem::take(&mut self.calls) {
            calls.push(json!({
                "id": call.id,
                "function": {
                    "name": call.name,
                    "arguments": parse_call_arguments(&call.args)?,
                }
            }));
            self.closed.insert(call.index);
        }
        Ok(vec![self.line(
            json!({"role": "assistant", "content": "", "tool_calls": calls}),
            false,
        )?])
    }

    fn encode(&mut self, event: Event) -> Result<Encoded, AdapterError> {
        match event {
            Event::Start => {
                self.started = true;
                Ok(Encoded::default())
            }
            Event::BlockStart { .. } | Event::BlockEnd { .. } => Ok(Encoded::default()),
            Event::ToolNamespace { .. } => Ok(Encoded::default()),
            // Ollama output media is outside this slice.
            Event::Image { .. } => Ok(Encoded::default()),
            // The assistant-message phase does not exist on the Ollama wire.
            Event::Phase { .. } => Ok(Encoded::default()),
            Event::Text {
                text, signature, ..
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini text signatures cannot be represented in ollama",
                    ));
                }
                let mut frames = self.flush_calls()?;
                frames.push(self.line(json!({"role": "assistant", "content": text}), false)?);
                Ok(Encoded::new(frames, true))
            }
            Event::Thinking { text, .. } => {
                let mut frames = self.flush_calls()?;
                frames.push(self.line(
                    json!({"role": "assistant", "content": "", "thinking": text}),
                    false,
                )?);
                Ok(Encoded::new(frames, true))
            }
            Event::Signature { .. } | Event::Opaque { .. } => Err(AdapterError::new(
                "thinking signatures cannot be represented in ollama",
            )),
            Event::ToolStart {
                index,
                id,
                name,
                signature,
                ..
            } => {
                if signature.is_some() {
                    return Err(AdapterError::new(
                        "Gemini tool signatures cannot be represented in ollama",
                    ));
                }
                if self.closed.contains(&index) || self.calls.iter().any(|call| call.index == index)
                {
                    return Err(AdapterError::new("ollama tool call started twice"));
                }
                self.retained.reserve_item(&id)?;
                self.retained.reserve(name.len())?;
                self.calls.push(StreamCall {
                    index,
                    id,
                    name,
                    args: String::new(),
                    signature: None,
                });
                Ok(Encoded::default())
            }
            Event::ToolArgs { index, text, .. } => {
                if self.closed.contains(&index) {
                    return Err(AdapterError::new(
                        "ollama tool arguments followed a completed call",
                    ));
                }
                self.retained.reserve(text.len())?;
                let call = self
                    .calls
                    .iter_mut()
                    .find(|call| call.index == index)
                    .ok_or_else(|| AdapterError::new("ollama tool arguments had no start"))?;
                call.args.push_str(&text);
                Ok(Encoded::default())
            }
            Event::Usage(tokens) => {
                self.usage.merge(tokens);
                Ok(Encoded::default())
            }
            Event::Finish { finish, .. } => {
                if self.finish.replace(finish).is_some() {
                    return Err(AdapterError::new(
                        "ollama stream received two finish reasons",
                    ));
                }
                Ok(Encoded::default())
            }
        }
    }

    fn finish(&mut self) -> Result<Encoded, AdapterError> {
        if !self.started {
            return Err(AdapterError::new("ollama stream did not begin"));
        }
        let finish = self.finish.ok_or_else(|| {
            AdapterError::new("source stream ended without a finish reason for ollama")
        })?;
        let mut frames = self.flush_calls()?;
        let done_reason = match finish {
            Finish::Length => "length",
            Finish::Stop | Finish::ToolCalls => "stop",
            Finish::ContentFilter | Finish::Refusal => {
                return Err(AdapterError::new(
                    "finish reason cannot be represented in ollama",
                ))
            }
        };
        let mut final_line = Map::new();
        final_line.insert("model".into(), Value::String(self.model.clone()));
        final_line.insert("created_at".into(), Value::String(String::new()));
        final_line.insert(
            "message".into(),
            json!({"role": "assistant", "content": ""}),
        );
        final_line.insert("done".into(), Value::Bool(true));
        final_line.insert("done_reason".into(), Value::String(done_reason.into()));
        if let Some(input) = self.usage.input {
            final_line.insert("prompt_eval_count".into(), Value::from(input));
        }
        if let Some(output) = self.usage.output {
            final_line.insert("eval_count".into(), Value::from(output));
        }
        frames.push(ndjson_line(&Value::Object(final_line))?);
        Ok(Encoded::terminal(frames))
    }
}

fn parse_call_arguments(text: &str) -> Result<Value, AdapterError> {
    if text.trim().is_empty() {
        return Ok(json!({}));
    }
    serde_json::from_str(text)
        .ok()
        .filter(Value::is_object)
        .ok_or_else(|| AdapterError::new("tool arguments must be one JSON object"))
}

fn ndjson_line(value: &Value) -> Result<Vec<u8>, AdapterError> {
    let mut out = serde_json::to_vec(value).expect("JSON value always serializes");
    let line = out.len();
    out.push(b'\n');
    if line > MAX_NDJSON_LINE_BYTES {
        return Err(AdapterError::new(
            "ollama stream line exceeds the reader line bound",
        ));
    }
    Ok(out)
}

// ---------------------------------------------------------------------------
// Finish mapping and usage rendering
// ---------------------------------------------------------------------------

/// Finite Chat finish mapping. `end_turn` and `max_tokens` are Anthropic-style
/// values some relays put in a Chat envelope; an unknown value defaults to a
/// normal stop, or to tool completion while a usable call is still open.
fn chat_finish(reason: &str, tool_calls: bool) -> Finish {
    match reason {
        "stop" | "end_turn" => Finish::Stop,
        "length" | "max_tokens" => Finish::Length,
        "tool_calls" | "function_call" => Finish::ToolCalls,
        "content_filter" => Finish::ContentFilter,
        _ => {
            if tool_calls {
                Finish::ToolCalls
            } else {
                Finish::Stop
            }
        }
    }
}

/// The strict same-protocol Chat finish vocabulary. Unknown values stay errors.
fn chat_finish_strict(reason: &str) -> Result<Finish, AdapterError> {
    match reason {
        "stop" => Ok(Finish::Stop),
        "length" => Ok(Finish::Length),
        "tool_calls" | "function_call" => Ok(Finish::ToolCalls),
        "content_filter" => Ok(Finish::ContentFilter),
        _ => Err(AdapterError::new(
            "openai-chat stream finish reason is not recognized",
        )),
    }
}

/// Finite Messages stop mapping. An unknown stop reason defaults to a normal
/// stop, or to tool completion when a usable tool block started.
fn messages_finish(reason: &str, tool_calls: bool) -> Finish {
    match reason {
        "end_turn" | "stop_sequence" => Finish::Stop,
        "max_tokens" | "model_context_window_exceeded" => Finish::Length,
        "tool_use" => {
            if tool_calls {
                Finish::ToolCalls
            } else {
                Finish::Stop
            }
        }
        "refusal" => Finish::Refusal,
        _ => {
            if tool_calls {
                Finish::ToolCalls
            } else {
                Finish::Stop
            }
        }
    }
}

/// The strict same-protocol Messages stop vocabulary. Unknown values stay
/// errors.
fn messages_finish_strict(reason: &str) -> Result<Finish, AdapterError> {
    match reason {
        "end_turn" | "stop_sequence" => Ok(Finish::Stop),
        "max_tokens" | "model_context_window_exceeded" => Ok(Finish::Length),
        "tool_use" => Ok(Finish::ToolCalls),
        "refusal" => Ok(Finish::Refusal),
        _ => Err(AdapterError::new(
            "anthropic-messages stop reason is not recognized",
        )),
    }
}

/// Validate the finite event/status pair before any final item or finish is
/// consumed. A known status that contradicts the terminal event remains a
/// source error. A missing, null or unrecognized future status is not success:
/// it falls through to the incomplete mapping instead. Only the same-wire
/// strict mode also rejects an unrecognized future status.
fn responses_check_terminal_status(
    kind: &str,
    status: &str,
    liberal: bool,
) -> Result<(), AdapterError> {
    let expected = if kind == "response.completed" {
        "completed"
    } else {
        "incomplete"
    };
    if status == expected {
        return Ok(());
    }
    if liberal && !responses_status_known(status) {
        return Ok(());
    }
    Err(AdapterError::new(if kind == "response.completed" {
        "openai-responses completed event did not carry a completed response"
    } else {
        "openai-responses incomplete event did not carry an incomplete response"
    }))
}

fn responses_status_known(status: &str) -> bool {
    matches!(
        status,
        "completed" | "incomplete" | "failed" | "queued" | "in_progress" | "cancelled"
    )
}

/// Finite Responses terminal mapping.
///
/// A completed status is the only success. Every other status is an
/// unsuccessful incomplete outcome: `max_output_tokens` maps to length,
/// `content_filter` stays filtered, and an absent or unknown reason defaults
/// to length under liberal conversion so an incomplete answer is never
/// presented as a complete stop. A present consumed value with the wrong type
/// is malformed, not missing.
fn responses_finish(
    response: &Map<String, Value>,
    status: Option<&str>,
    tool_calls: bool,
    refusal: bool,
    liberal: bool,
) -> Result<Finish, AdapterError> {
    if status == Some("completed") {
        return Ok(if tool_calls {
            Finish::ToolCalls
        } else if refusal {
            Finish::Refusal
        } else {
            Finish::Stop
        });
    }
    let reason = match response.get("incomplete_details") {
        None | Some(Value::Null) => None,
        Some(raw) => {
            let details = as_object(raw, "incomplete details")?;
            match details.get("reason") {
                None | Some(Value::Null) => None,
                Some(Value::String(reason)) => Some(reason.as_str()),
                Some(_) => {
                    return Err(AdapterError::new(
                        "openai-responses incomplete_details.reason must be a string",
                    ))
                }
            }
        }
    };
    match reason {
        Some("max_output_tokens") => Ok(Finish::Length),
        Some("content_filter") => Ok(Finish::ContentFilter),
        _ if liberal => Ok(Finish::Length),
        _ => Err(AdapterError::new(
            "openai-responses incomplete reason is not recognized",
        )),
    }
}

fn responses_status(finish: Finish) -> (&'static str, Option<&'static str>) {
    match finish {
        Finish::Length => ("incomplete", Some("max_output_tokens")),
        Finish::ContentFilter => ("incomplete", Some("content_filter")),
        Finish::Stop | Finish::ToolCalls | Finish::Refusal => ("completed", None),
    }
}

/// The assistant-message phase tri-state a Responses message item declared.
/// An absent member stays absent; an explicit null is not the same as an
/// empty string.
fn responses_message_phase(item: &Map<String, Value>) -> Result<ResponsePhase, AdapterError> {
    match item.get("phase") {
        None => Ok(ResponsePhase::absent()),
        Some(Value::Null) => Ok(ResponsePhase::null()),
        Some(Value::String(value)) => Ok(ResponsePhase::value(value.clone())),
        Some(_) => Err(AdapterError::new(
            "openai-responses message phase must be a string or null",
        )),
    }
}

/// Write the assistant-message phase tri-state onto an outgoing message item.
/// An absent phase writes no member at all.
fn set_responses_phase(item: &mut Value, phase: &ResponsePhase) {
    if !phase.present {
        return;
    }
    if let Some(object) = item.as_object_mut() {
        object.insert(
            "phase".to_string(),
            if phase.null {
                Value::Null
            } else {
                Value::String(phase.value.clone())
            },
        );
    }
}

/// Why an upstream reported dropping replayed reasoning. Only the finite
/// reason vocabulary is retained; ids and any other member are discarded.
fn responses_input_transformations(
    response: &Map<String, Value>,
    liberal: bool,
) -> Result<Vec<InputTransformation>, AdapterError> {
    let Some(raw) = response.get("input_transformations") else {
        return Ok(Vec::new());
    };
    if raw.is_null() {
        return if liberal {
            Ok(Vec::new())
        } else {
            Err(AdapterError::new("input_transformations must be an array"))
        };
    }
    let entries = as_array(raw, "input_transformations")?;
    let mut reasons = Vec::with_capacity(entries.len());
    for raw_entry in entries {
        let entry = as_object(raw_entry, "input transformation")?;
        let reason = opt_str(entry, "reason")?.unwrap_or("");
        if reason.is_empty() {
            continue;
        }
        reasons.push(match reason {
            "organization_mismatch" => InputTransformation::OrganizationMismatch,
            "end_user_mismatch" => InputTransformation::EndUserMismatch,
            "model_mismatch" => InputTransformation::ModelMismatch,
            "prefix_mismatch" => InputTransformation::PrefixMismatch,
            "turn_boundary" => InputTransformation::TurnBoundary,
            _ => InputTransformation::Unknown,
        });
    }
    Ok(reasons)
}

fn chat_usage(tokens: Tokens) -> Value {
    let mut usage = Map::new();
    if let Some(input) = tokens.input {
        usage.insert("prompt_tokens".to_string(), json!(input));
    }
    if let Some(output) = tokens.output {
        usage.insert("completion_tokens".to_string(), json!(output));
    }
    if let (Some(input), Some(output)) = (tokens.input, tokens.output) {
        usage.insert(
            "total_tokens".to_string(),
            json!(input.saturating_add(output)),
        );
    }
    if let Some(cached) = tokens.cached_read {
        usage.insert(
            "prompt_tokens_details".to_string(),
            json!({"cached_tokens": cached}),
        );
    }
    if let Some(reasoning) = tokens.reasoning {
        usage.insert(
            "completion_tokens_details".to_string(),
            json!({"reasoning_tokens": reasoning}),
        );
    }
    // Chat has no standard cache-write counter; dropping it is a protocol
    // limitation, not a zero. The inclusive prompt_tokens still carries it.
    Value::Object(usage)
}

fn responses_usage(tokens: Tokens) -> Value {
    let mut usage = Map::new();
    if let Some(input) = tokens.input {
        usage.insert("input_tokens".to_string(), json!(input));
    }
    if let Some(output) = tokens.output {
        usage.insert("output_tokens".to_string(), json!(output));
    }
    if let Some(cached) = tokens.cached_read {
        usage.insert(
            "input_tokens_details".to_string(),
            json!({"cached_tokens": cached}),
        );
    }
    if let Some(reasoning) = tokens.reasoning {
        usage.insert(
            "output_tokens_details".to_string(),
            json!({"reasoning_tokens": reasoning}),
        );
    }
    if let (Some(input), Some(output)) = (tokens.input, tokens.output) {
        usage.insert(
            "total_tokens".to_string(),
            json!(input.saturating_add(output)),
        );
    }
    // Responses has no standard cache-write counter; dropping it is a protocol
    // limitation, not a zero. The inclusive input_tokens still carries it.
    Value::Object(usage)
}

/// A cache-write split is usable only when the inclusive input can carry the
/// read and write counters. An incompatible split falls back to the pre-write
/// behavior: the write is ignored rather than inflating the source total.
fn messages_cache_write(tokens: Tokens) -> Option<u64> {
    let write = tokens.cache_write?;
    if let Some(input) = tokens.input {
        if tokens.cached_read.unwrap_or(0).saturating_add(write) > input {
            return None;
        }
    }
    Some(write)
}

fn messages_usage(tokens: Tokens) -> Value {
    let mut usage = Map::new();
    let cache_write = messages_cache_write(tokens);
    if let Some(input) = tokens.input {
        let uncached = input
            .saturating_sub(tokens.cached_read.unwrap_or(0))
            .saturating_sub(cache_write.unwrap_or(0));
        usage.insert("input_tokens".to_string(), json!(uncached));
    }
    if let Some(write) = cache_write {
        usage.insert("cache_creation_input_tokens".to_string(), json!(write));
    }
    if let Some(read) = tokens.cached_read {
        usage.insert("cache_read_input_tokens".to_string(), json!(read));
    }
    if let Some(output) = tokens.output {
        usage.insert("output_tokens".to_string(), json!(output));
    }
    Value::Object(usage)
}

/// Exact serialized length of [`messages_usage`]. A frame sized with this
/// length needs no reallocation and no boxed `Bytes` owner when it is handed
/// downstream.
fn messages_usage_len(tokens: Tokens) -> usize {
    const INPUT: usize = "\"input_tokens\":".len();
    const CACHE_WRITE: usize = "\"cache_creation_input_tokens\":".len();
    const CACHE_READ: usize = "\"cache_read_input_tokens\":".len();
    const OUTPUT: usize = "\"output_tokens\":".len();
    let mut fields = 0usize;
    let mut len = 2usize;
    let cache_write = messages_cache_write(tokens);
    if let Some(input) = tokens.input {
        let uncached = input
            .saturating_sub(tokens.cached_read.unwrap_or(0))
            .saturating_sub(cache_write.unwrap_or(0));
        fields += 1;
        len += INPUT + decimal_len_u64(uncached);
    }
    if let Some(write) = cache_write {
        fields += 1;
        len += CACHE_WRITE + decimal_len_u64(write);
    }
    if let Some(read) = tokens.cached_read {
        fields += 1;
        len += CACHE_READ + decimal_len_u64(read);
    }
    if let Some(output) = tokens.output {
        fields += 1;
        len += OUTPUT + decimal_len_u64(output);
    }
    len + fields.saturating_sub(1)
}

// ---------------------------------------------------------------------------
// Source usage parsing
// ---------------------------------------------------------------------------

fn parse_chat_usage(object: &Map<String, Value>) -> Result<Option<Tokens>, AdapterError> {
    let Some(raw) = object.get("usage") else {
        return Ok(None);
    };
    if raw.is_null() {
        return Ok(None);
    }
    let usage = as_object(raw, "chat usage")?;
    let mut tokens = Tokens {
        input: opt_u64(usage, "prompt_tokens")?,
        output: opt_u64(usage, "completion_tokens")?,
        cache_write: opt_u64(usage, "cache_creation_input_tokens")?,
        ..Tokens::default()
    };
    tokens.cached_read = opt_u64(usage, "prompt_cache_hit_tokens")?;
    if tokens.cached_read.is_none() {
        tokens.cached_read = opt_u64(usage, "cache_read_input_tokens")?;
    }
    if let Some(details) = usage.get("prompt_tokens_details") {
        if !details.is_null() {
            let details = as_object(details, "prompt token details")?;
            if let Some(cached) = opt_u64(details, "cached_tokens")? {
                tokens.cached_read = Some(cached);
            }
            if tokens.cache_write.is_none() {
                tokens.cache_write = opt_detail_u64(details, "cache_creation_input_tokens");
                if tokens.cache_write.is_none() {
                    tokens.cache_write = opt_detail_u64(details, "cache_write_tokens");
                }
            }
        }
    }
    if let Some(details) = usage.get("completion_tokens_details") {
        if !details.is_null() {
            let details = as_object(details, "completion token details")?;
            tokens.reasoning = opt_u64(details, "reasoning_tokens")?;
        }
    }
    if tokens.is_empty() {
        Ok(None)
    } else {
        Ok(Some(tokens))
    }
}

fn parse_messages_usage(object: &Map<String, Value>) -> Result<Option<Tokens>, AdapterError> {
    let usage = match object.get("message") {
        Some(message) if !message.is_null() => {
            let message = as_object(message, "message_start message")?;
            message.get("usage")
        }
        _ => object.get("usage"),
    };
    let Some(raw) = usage else {
        return Ok(None);
    };
    if raw.is_null() {
        return Ok(None);
    }
    let usage = as_object(raw, "messages usage")?;
    messages_tokens(usage)
}

fn parse_messages_delta_usage(object: &Map<String, Value>) -> Result<Option<Tokens>, AdapterError> {
    let Some(raw) = object.get("usage") else {
        return Ok(None);
    };
    if raw.is_null() {
        return Ok(None);
    }
    let usage = as_object(raw, "message_delta usage")?;
    messages_tokens(usage)
}

fn messages_tokens(usage: &Map<String, Value>) -> Result<Option<Tokens>, AdapterError> {
    let direct = opt_u64(usage, "input_tokens")?;
    let cached = opt_u64(usage, "cache_read_input_tokens")?;
    let write = opt_u64(usage, "cache_creation_input_tokens")?;
    let output = opt_u64(usage, "output_tokens")?;
    if direct.is_none() && cached.is_none() && write.is_none() && output.is_none() {
        return Ok(None);
    }
    // Anthropic's input_tokens excludes cache reads and writes. The shared IR
    // input counter is inclusive, matching Chat and Responses. A frame that
    // reports only some of the three split counters leaves the inclusive total
    // unknown; merging that partial observation must not replace a complete
    // total reported at message_start.
    let input = match (direct, cached, write) {
        (Some(base), Some(read), Some(write)) => {
            match base
                .checked_add(read)
                .and_then(|sum| sum.checked_add(write))
            {
                Some(input) => Some(input),
                // A malformed split total invalidates this observation, as in
                // the pinned codec; it must not become a stream failure.
                None => return Ok(None),
            }
        }
        _ => None,
    };
    Ok(Some(Tokens {
        input,
        output,
        cached_read: cached,
        cache_write: write,
        reasoning: None,
    }))
}

fn parse_responses_usage(object: &Map<String, Value>) -> Result<Option<Tokens>, AdapterError> {
    let Some(raw) = object.get("usage") else {
        return Ok(None);
    };
    if raw.is_null() {
        return Ok(None);
    }
    let usage = as_object(raw, "responses usage")?;
    let mut tokens = Tokens {
        input: opt_u64(usage, "input_tokens")?,
        output: opt_u64(usage, "output_tokens")?,
        ..Tokens::default()
    };
    if let Some(details) = usage.get("input_tokens_details") {
        if !details.is_null() {
            let details = as_object(details, "input token details")?;
            tokens.cached_read = opt_u64(details, "cached_tokens")?;
            tokens.cache_write = opt_detail_u64(details, "cache_write_tokens");
        }
    }
    // Prefer the documented nested cache-write field. The top-level Anthropic
    // spelling remains the legacy fallback only when the nested field is absent.
    if tokens.cache_write.is_none() {
        tokens.cache_write = opt_u64(usage, "cache_creation_input_tokens")?;
    }
    if let Some(details) = usage.get("output_tokens_details") {
        if !details.is_null() {
            let details = as_object(details, "output token details")?;
            tokens.reasoning = opt_u64(details, "reasoning_tokens")?;
        }
    }
    if tokens.is_empty() {
        Ok(None)
    } else {
        Ok(Some(tokens))
    }
}

// ---------------------------------------------------------------------------
// JSON helpers and small utilities
// ---------------------------------------------------------------------------

fn as_object<'a>(
    value: &'a Value,
    what: &'static str,
) -> Result<&'a Map<String, Value>, AdapterError> {
    value
        .as_object()
        .ok_or_else(|| AdapterError::new(format!("{what} is not a JSON object")))
}

fn as_array<'a>(value: &'a Value, what: &'static str) -> Result<&'a Vec<Value>, AdapterError> {
    value
        .as_array()
        .ok_or_else(|| AdapterError::new(format!("{what} is not a JSON array")))
}

fn req_str<'a>(object: &'a Map<String, Value>, key: &'static str) -> Result<&'a str, AdapterError> {
    object
        .get(key)
        .and_then(Value::as_str)
        .ok_or_else(|| AdapterError::new(format!("{key} must be a string")))
}

fn opt_str<'a>(
    object: &'a Map<String, Value>,
    key: &'static str,
) -> Result<Option<&'a str>, AdapterError> {
    match object.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(value)) => Ok(Some(value)),
        Some(_) => Err(AdapterError::new(format!("{key} must be a string"))),
    }
}

fn opt_string_value<'a>(
    value: &'a Value,
    what: &'static str,
) -> Result<Option<&'a str>, AdapterError> {
    match value {
        Value::Null => Ok(None),
        Value::String(value) => Ok(Some(value)),
        _ => Err(AdapterError::new(format!("{what} must be a string"))),
    }
}

fn opt_u64(object: &Map<String, Value>, key: &'static str) -> Result<Option<u64>, AdapterError> {
    match object.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::Number(number)) => {
            if let Some(value) = number.as_u64() {
                Ok(Some(value))
            } else if let Some(value) = number.as_i64() {
                if value >= 0 {
                    Ok(Some(value as u64))
                } else {
                    Err(AdapterError::new(format!("{key} must not be negative")))
                }
            } else if let Some(value) = number.as_f64() {
                if value.is_finite() && value >= 0.0 {
                    Ok(Some(value as u64))
                } else {
                    Err(AdapterError::new(format!(
                        "{key} must be a non-negative integer"
                    )))
                }
            } else {
                Err(AdapterError::new(format!("{key} must be an integer")))
            }
        }
        Some(_) => Err(AdapterError::new(format!("{key} must be an integer"))),
    }
}

/// New optional usage details are observations, not stream invariants. A
/// malformed value makes just that detail unusable; an otherwise valid body or
/// stream must not fail because of it.
fn opt_detail_u64(object: &Map<String, Value>, key: &'static str) -> Option<u64> {
    opt_u64(object, key).ok().flatten()
}

/// Whether a Chat delta still carries answer content. Unknown members and
/// metadata such as `provider` or `native_finish_reason` are not content, so a
/// metadata-only frame after the finish reason does not rewrite the completion.
fn chat_delta_has_content(delta: &Map<String, Value>) -> bool {
    let non_empty = |key: &str| {
        delta
            .get(key)
            .is_some_and(|value| !value.is_null() && !value.as_str().is_some_and(str::is_empty))
    };
    non_empty("content")
        || non_empty("reasoning_content")
        || non_empty("reasoning")
        || non_empty("refusal")
        || delta
            .get("tool_calls")
            .is_some_and(|value| !value.is_null() && value.as_array().is_none_or(|a| !a.is_empty()))
        || delta.get("function_call").is_some_and(|value| {
            !value.is_null() && value.as_object().is_none_or(|o| !o.is_empty())
        })
}

/// The strict same-protocol Chat delta emptiness rule: every non-role member
/// that is not an empty string or null counts as content.
fn chat_delta_is_empty(delta: &Map<String, Value>) -> bool {
    delta.iter().all(|(key, value)| {
        key == "role" || value.is_null() || value.as_str().is_some_and(str::is_empty)
    })
}

fn sanitize_anthropic_tool_id(id: &str) -> String {
    let mut out = String::with_capacity(id.len());
    for byte in id.bytes() {
        if byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-' {
            out.push(byte as char);
        } else {
            out.push('_');
        }
    }
    if out.is_empty() {
        "toolu_empty".to_string()
    } else {
        out
    }
}

fn now_seconds() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|duration| duration.as_secs() as i64)
        .unwrap_or(0)
}
#[cfg(test)]
mod tests {
    use super::*;
    use crate::sse::SseDecoder;
    use crate::tool_names::ToolNameMap;

    fn run(
        from: Protocol,
        to: Protocol,
        wire: &str,
    ) -> Result<(Vec<Vec<u8>>, bool, bool), AdapterError> {
        let mut decoder = SseDecoder::new();
        let events = decoder.feed(wire.as_bytes());
        let mut translator = StreamTranslator::new(from, to, "build", "resp_test");
        let mut frames = Vec::new();
        let mut semantic = false;
        let mut terminal = false;
        for event in events {
            let data = event.data.trim();
            if data == "[DONE]" {
                let step = translator.push(ParsedFrame::Done)?;
                semantic |= step.semantic;
                terminal |= step.terminal;
                frames.extend(step.frames);
                drain_steps(&mut translator, &mut frames, &mut semantic, &mut terminal)?;
                continue;
            }
            let value: Value = serde_json::from_str(data)
                .map_err(|_| AdapterError::new("test fixture is not JSON"))?;
            let step = translator.push(ParsedFrame::Json {
                event: event.event.as_deref(),
                value: &value,
            })?;
            semantic |= step.semantic;
            terminal |= step.terminal;
            frames.extend(step.frames);
            drain_steps(&mut translator, &mut frames, &mut semantic, &mut terminal)?;
        }
        // Gemini's genuine terminal is the clean framed EOF after its finish
        // reason, not the frame that carried the reason.
        if from == Protocol::Gemini {
            let step = translator.push(ParsedFrame::CleanEof)?;
            semantic |= step.semantic;
            terminal |= step.terminal;
            frames.extend(step.frames);
            drain_steps(&mut translator, &mut frames, &mut semantic, &mut terminal)?;
        }
        Ok((frames, semantic, terminal))
    }

    fn drain_steps(
        translator: &mut StreamTranslator,
        frames: &mut Vec<Vec<u8>>,
        semantic: &mut bool,
        terminal: &mut bool,
    ) -> Result<(), AdapterError> {
        while let Some(step) = translator.drain()? {
            *semantic |= step.semantic;
            *terminal |= step.terminal;
            frames.extend(step.frames);
        }
        Ok(())
    }

    fn translate(from: Protocol, to: Protocol, wire: &str) -> (Vec<Vec<u8>>, bool, bool) {
        run(from, to, wire).unwrap()
    }

    fn chat_completed_wire(usage: &str) -> String {
        format!(
            "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"role\":\"assistant\",\"content\":\"x\"}},\"finish_reason\":\"stop\"}}]}}\n\ndata: {{\"choices\":[],\"usage\":{usage}}}\n\ndata: [DONE]\n\n"
        )
    }

    fn responses_completed_wire(usage: &str) -> String {
        format!(
            "event: response.created\ndata: {{\"type\":\"response.created\",\"response\":{{\"id\":\"resp_up\",\"object\":\"response\",\"model\":\"wire-large\",\"status\":\"in_progress\",\"output\":[]}}}}\n\nevent: response.completed\ndata: {{\"type\":\"response.completed\",\"response\":{{\"id\":\"resp_up\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"wire-large\",\"output\":[{{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{{\"type\":\"output_text\",\"text\":\"x\",\"annotations\":[]}}]}}],\"usage\":{usage}}}}}\n\n"
        )
    }

    fn messages_usage_of(from: Protocol, wire: &str) -> Value {
        let (frames, _, _) = translate(from, Protocol::AnthropicMessages, wire);
        view(Protocol::AnthropicMessages, &frames)
            .usage
            .expect("translated messages usage")
    }

    #[test]
    fn messages_usage_len_matches_the_serialized_usage() {
        for tokens in [
            Tokens::default(),
            Tokens {
                input: Some(100),
                ..Tokens::default()
            },
            Tokens {
                input: Some(100),
                output: Some(50),
                cached_read: Some(30),
                cache_write: Some(20),
                ..Tokens::default()
            },
            Tokens {
                input: Some(100),
                output: Some(50),
                cached_read: Some(80),
                cache_write: Some(30),
                ..Tokens::default()
            },
            Tokens {
                output: Some(u64::MAX),
                cache_write: Some(u64::MAX),
                ..Tokens::default()
            },
        ] {
            let serialized = serde_json::to_vec(&messages_usage(tokens)).expect("usage JSON");
            assert_eq!(
                messages_usage_len(tokens),
                serialized.len(),
                "exact message_start usage length for {tokens:?}"
            );
        }
    }

    fn push_wire(
        translator: &mut StreamTranslator,
        wire: &str,
    ) -> Result<(Vec<Vec<u8>>, bool, bool), AdapterError> {
        let mut decoder = SseDecoder::new();
        let events = decoder.feed(wire.as_bytes());
        let mut frames = Vec::new();
        let mut semantic = false;
        let mut terminal = false;
        for event in events {
            let data = event.data.trim();
            if data == "[DONE]" {
                let step = translator.push(ParsedFrame::Done)?;
                semantic |= step.semantic;
                terminal |= step.terminal;
                frames.extend(step.frames);
                drain_steps(translator, &mut frames, &mut semantic, &mut terminal)?;
                continue;
            }
            let value: Value = serde_json::from_str(data)
                .map_err(|_| AdapterError::new("test fixture is not JSON"))?;
            let step = translator.push(ParsedFrame::Json {
                event: event.event.as_deref(),
                value: &value,
            })?;
            semantic |= step.semantic;
            terminal |= step.terminal;
            frames.extend(step.frames);
            drain_steps(translator, &mut frames, &mut semantic, &mut terminal)?;
        }
        Ok((frames, semantic, terminal))
    }

    fn run_with_limits(
        from: Protocol,
        to: Protocol,
        wire: &str,
        max_waiting_tool_bytes: usize,
        budget: Arc<InFlightByteBudget>,
    ) -> Result<(Vec<Vec<u8>>, bool, bool), AdapterError> {
        let mut translator = StreamTranslator::with_limits(
            from,
            to,
            "build",
            "resp_test",
            max_waiting_tool_bytes,
            budget,
        );
        push_wire(&mut translator, wire)
    }

    fn push_values(
        translator: &mut StreamTranslator,
        frames: &[(Option<&str>, Value)],
    ) -> Result<(Vec<Vec<u8>>, bool, bool), AdapterError> {
        let mut out = Vec::new();
        let mut semantic = false;
        let mut terminal = false;
        for (event, value) in frames {
            let step = translator.push(ParsedFrame::Json {
                event: *event,
                value,
            })?;
            semantic |= step.semantic;
            terminal |= step.terminal;
            out.extend(step.frames);
            drain_steps(translator, &mut out, &mut semantic, &mut terminal)?;
        }
        Ok((out, semantic, terminal))
    }

    fn chat_frame(value: Value) -> String {
        format!("data: {value}\n\n")
    }

    fn response_frame(name: &str, value: Value) -> String {
        format!("event: {name}\ndata: {value}\n\n")
    }

    fn chat_role() -> String {
        chat_frame(json!({
            "choices": [{
                "index": 0,
                "delta": {"role": "assistant"},
                "finish_reason": null,
            }],
        }))
    }

    fn chat_tool_call(index: usize, id: &str, name: &str, arguments: &str) -> String {
        chat_frame(json!({
            "choices": [{
                "index": 0,
                "delta": {"tool_calls": [{
                    "index": index,
                    "id": id,
                    "type": "function",
                    "function": {"name": name, "arguments": arguments},
                }]},
                "finish_reason": null,
            }],
        }))
    }

    fn chat_text(text: &str) -> String {
        chat_frame(json!({
            "choices": [{
                "index": 0,
                "delta": {"content": text},
                "finish_reason": null,
            }],
        }))
    }

    fn chat_finish(reason: &str) -> String {
        chat_frame(json!({
            "choices": [{"index": 0, "delta": {}, "finish_reason": reason}],
        }))
    }

    fn response_created() -> String {
        response_frame(
            "response.created",
            json!({
                "type": "response.created",
                "response": {
                    "id": "r", "object": "response", "model": "wire",
                    "status": "in_progress", "output": [],
                },
            }),
        )
    }

    fn response_message_added(item_id: &str, output_index: usize) -> String {
        response_frame(
            "response.output_item.added",
            json!({
                "type": "response.output_item.added",
                "output_index": output_index,
                "item": {
                    "type": "message", "id": item_id,
                    "role": "assistant", "content": [],
                },
            }),
        )
    }

    fn response_text_delta(item_id: &str, output_index: usize, delta: &str) -> String {
        response_frame(
            "response.output_text.delta",
            json!({
                "type": "response.output_text.delta",
                "item_id": item_id, "output_index": output_index,
                "content_index": 0, "delta": delta,
            }),
        )
    }

    fn response_function_added(
        item_id: &str,
        call_id: &str,
        name: &str,
        output_index: usize,
    ) -> String {
        response_frame(
            "response.output_item.added",
            json!({
                "type": "response.output_item.added",
                "output_index": output_index,
                "item": {
                    "type": "function_call", "id": item_id, "call_id": call_id,
                    "name": name, "arguments": "", "status": "in_progress",
                },
            }),
        )
    }

    fn response_args_delta(item_id: &str, output_index: usize, delta: &str) -> String {
        response_frame(
            "response.function_call_arguments.delta",
            json!({
                "type": "response.function_call_arguments.delta",
                "item_id": item_id, "output_index": output_index, "delta": delta,
            }),
        )
    }

    fn response_args_done(item_id: &str, output_index: usize, arguments: &str) -> String {
        response_frame(
            "response.function_call_arguments.done",
            json!({
                "type": "response.function_call_arguments.done",
                "item_id": item_id, "output_index": output_index, "arguments": arguments,
            }),
        )
    }

    fn response_output_item_done(item: Value) -> String {
        response_frame(
            "response.output_item.done",
            json!({"type": "response.output_item.done", "item": item}),
        )
    }

    fn response_completed(output: Value) -> String {
        response_frame(
            "response.completed",
            json!({
                "type": "response.completed",
                "response": {
                    "id": "r", "object": "response", "status": "completed",
                    "model": "wire", "output": output,
                },
            }),
        )
    }

    fn function_item(item_id: &str, call_id: &str, name: &str, arguments: &str) -> Value {
        json!({
            "type": "function_call", "id": item_id, "call_id": call_id,
            "name": name, "arguments": arguments, "status": "completed",
        })
    }

    fn messages_trace(events: &[(Option<String>, Value)]) -> Vec<String> {
        let mut out = Vec::new();
        for (_, value) in events {
            let object = value.as_object().unwrap();
            match object.get("type").and_then(Value::as_str) {
                Some("content_block_start") => {
                    let index = object.get("index").and_then(Value::as_u64).unwrap();
                    let block = object
                        .get("content_block")
                        .and_then(Value::as_object)
                        .unwrap();
                    let kind = block.get("type").and_then(Value::as_str).unwrap();
                    let id = block.get("id").and_then(Value::as_str).unwrap_or("");
                    out.push(format!("start:{index}:{kind}:{id}"));
                }
                Some("content_block_delta") => {
                    let index = object.get("index").and_then(Value::as_u64).unwrap();
                    let delta = object.get("delta").and_then(Value::as_object).unwrap();
                    let kind = delta.get("type").and_then(Value::as_str).unwrap();
                    let text = match kind {
                        "text_delta" => delta.get("text").and_then(Value::as_str),
                        "thinking_delta" => delta.get("thinking").and_then(Value::as_str),
                        "input_json_delta" => delta.get("partial_json").and_then(Value::as_str),
                        "signature_delta" => delta.get("signature").and_then(Value::as_str),
                        other => panic!("unknown delta {other}"),
                    }
                    .unwrap_or("");
                    out.push(format!("delta:{index}:{kind}:{text}"));
                }
                Some("content_block_stop") => {
                    let index = object.get("index").and_then(Value::as_u64).unwrap();
                    out.push(format!("stop:{index}"));
                }
                _ => {}
            }
        }
        out
    }

    fn translated_events(frames: &[Vec<u8>]) -> Vec<(Option<String>, Value)> {
        let mut decoder = SseDecoder::new();
        let mut out = Vec::new();
        for frame in frames {
            for event in decoder.feed(frame) {
                if event.data.trim() == "[DONE]" {
                    out.push((event.event.clone(), Value::String("[DONE]".to_string())));
                } else {
                    out.push((
                        event.event.clone(),
                        serde_json::from_str(&event.data).unwrap(),
                    ));
                }
            }
        }
        for event in decoder.finish() {
            if event.data.trim() != "[DONE]" {
                out.push((
                    event.event.clone(),
                    serde_json::from_str(&event.data).unwrap(),
                ));
            }
        }
        out
    }

    #[derive(Default, Debug)]
    struct View {
        model: String,
        text: String,
        thinking: String,
        finish: String,
        terminal: bool,
        tools: Vec<(String, String, String)>,
        usage: Option<Value>,
    }

    fn chat_view(events: &[(Option<String>, Value)]) -> View {
        let mut view = View::default();
        let mut tools: BTreeMap<usize, (String, String, String)> = BTreeMap::new();
        for (_, value) in events {
            if value.as_str() == Some("[DONE]") {
                view.terminal = true;
                continue;
            }
            let object = value.as_object().unwrap();
            if let Some(model) = object.get("model").and_then(Value::as_str) {
                view.model = model.to_string();
            }
            if let Some(usage) = object.get("usage") {
                if !usage.is_null() {
                    view.usage = Some(usage.clone());
                }
            }
            let Some(choices) = object.get("choices").and_then(Value::as_array) else {
                continue;
            };
            for choice in choices {
                if let Some(delta) = choice.get("delta") {
                    view.text
                        .push_str(delta.get("content").and_then(Value::as_str).unwrap_or(""));
                    view.thinking.push_str(
                        delta
                            .get("reasoning_content")
                            .and_then(Value::as_str)
                            .unwrap_or(""),
                    );
                    if let Some(calls) = delta.get("tool_calls").and_then(Value::as_array) {
                        for call in calls {
                            let index =
                                call.get("index").and_then(Value::as_u64).unwrap_or(0) as usize;
                            let entry = tools.entry(index).or_default();
                            if let Some(id) = call.get("id").and_then(Value::as_str) {
                                if !id.is_empty() {
                                    entry.0 = id.to_string();
                                }
                            }
                            if let Some(function) = call.get("function") {
                                if let Some(name) = function.get("name").and_then(Value::as_str) {
                                    if !name.is_empty() {
                                        entry.1 = name.to_string();
                                    }
                                }
                                entry.2.push_str(
                                    function
                                        .get("arguments")
                                        .and_then(Value::as_str)
                                        .unwrap_or(""),
                                );
                            }
                        }
                    }
                }
                if let Some(finish) = choice.get("finish_reason").and_then(Value::as_str) {
                    if !finish.is_empty() {
                        view.finish = finish.to_string();
                    }
                }
            }
        }
        view.tools = tools.into_values().collect();
        view
    }

    fn messages_view(events: &[(Option<String>, Value)]) -> View {
        let mut view = View::default();
        let mut tools: BTreeMap<usize, (String, String, String)> = BTreeMap::new();
        let mut usage = Map::new();
        for (name, value) in events {
            let object = value.as_object().unwrap();
            let kind = object.get("type").and_then(Value::as_str).unwrap_or("");
            assert_eq!(name.as_deref(), Some(kind), "named event must match type");
            match kind {
                "message_start" => {
                    let message = object.get("message").unwrap().as_object().unwrap();
                    view.model = message
                        .get("model")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .to_string();
                    if let Some(u) = message.get("usage").and_then(Value::as_object) {
                        for (k, v) in u {
                            usage.insert(k.clone(), v.clone());
                        }
                    }
                }
                "content_block_start" => {
                    let index = object.get("index").and_then(Value::as_u64).unwrap_or(0) as usize;
                    let block = object.get("content_block").unwrap().as_object().unwrap();
                    if block.get("type").and_then(Value::as_str) == Some("tool_use") {
                        tools.insert(
                            index,
                            (
                                block
                                    .get("id")
                                    .and_then(Value::as_str)
                                    .unwrap_or("")
                                    .to_string(),
                                block
                                    .get("name")
                                    .and_then(Value::as_str)
                                    .unwrap_or("")
                                    .to_string(),
                                String::new(),
                            ),
                        );
                    }
                }
                "content_block_delta" => {
                    let index = object.get("index").and_then(Value::as_u64).unwrap_or(0) as usize;
                    let delta = object.get("delta").unwrap().as_object().unwrap();
                    match delta.get("type").and_then(Value::as_str) {
                        Some("text_delta") => view
                            .text
                            .push_str(delta.get("text").and_then(Value::as_str).unwrap_or("")),
                        Some("thinking_delta") => view
                            .thinking
                            .push_str(delta.get("thinking").and_then(Value::as_str).unwrap_or("")),
                        Some("input_json_delta") => {
                            if let Some(tool) = tools.get_mut(&index) {
                                tool.2.push_str(
                                    delta
                                        .get("partial_json")
                                        .and_then(Value::as_str)
                                        .unwrap_or(""),
                                );
                            }
                        }
                        _ => {}
                    }
                }
                "message_delta" => {
                    if let Some(delta) = object.get("delta").and_then(Value::as_object) {
                        if let Some(reason) = delta.get("stop_reason").and_then(Value::as_str) {
                            if !reason.is_empty() {
                                view.finish = reason.to_string();
                            }
                        }
                    }
                    if let Some(u) = object.get("usage").and_then(Value::as_object) {
                        for (k, v) in u {
                            usage.insert(k.clone(), v.clone());
                        }
                    }
                }
                "message_stop" => view.terminal = true,
                _ => {}
            }
        }
        if !usage.is_empty() {
            view.usage = Some(Value::Object(usage));
        }
        view.tools = tools.into_values().collect();
        view
    }

    fn messages_blocks(events: &[(Option<String>, Value)]) -> Vec<(String, String)> {
        let mut blocks: Vec<(String, String)> = Vec::new();
        for (_, value) in events {
            let object = value.as_object().unwrap();
            match object.get("type").and_then(Value::as_str) {
                Some("content_block_start") => {
                    let block = object
                        .get("content_block")
                        .and_then(Value::as_object)
                        .unwrap();
                    let kind = block.get("type").and_then(Value::as_str).unwrap();
                    blocks.push((kind.to_string(), String::new()));
                }
                Some("content_block_delta") => {
                    let delta = object.get("delta").and_then(Value::as_object).unwrap();
                    let text = match delta.get("type").and_then(Value::as_str) {
                        Some("text_delta") => delta.get("text").and_then(Value::as_str),
                        Some("thinking_delta") => delta.get("thinking").and_then(Value::as_str),
                        Some("input_json_delta") => {
                            delta.get("partial_json").and_then(Value::as_str)
                        }
                        _ => None,
                    }
                    .unwrap_or("");
                    if let Some(last) = blocks.last_mut() {
                        last.1.push_str(text);
                    }
                }
                _ => {}
            }
        }
        blocks
    }

    fn responses_view(events: &[(Option<String>, Value)]) -> View {
        let mut view = View::default();
        let mut tools: BTreeMap<usize, (String, String, String)> = BTreeMap::new();
        for (name, value) in events {
            let object = value.as_object().unwrap();
            let kind = object.get("type").and_then(Value::as_str).unwrap_or("");
            assert_eq!(name.as_deref(), Some(kind), "named event must match type");
            if let Some(response) = object.get("response").and_then(Value::as_object) {
                if let Some(model) = response.get("model").and_then(Value::as_str) {
                    view.model = model.to_string();
                }
                if let Some(usage) = response.get("usage") {
                    if !usage.is_null() {
                        view.usage = Some(usage.clone());
                    }
                }
                if let Some(status) = response.get("status").and_then(Value::as_str) {
                    if !status.is_empty()
                        && kind != "response.created"
                        && kind != "response.in_progress"
                    {
                        view.finish = status.to_string();
                    }
                    if kind == "response.completed" || kind == "response.incomplete" {
                        view.finish = status.to_string();
                        view.terminal = true;
                    }
                }
            }
            match kind {
                "response.output_item.added" => {
                    let index = object
                        .get("output_index")
                        .and_then(Value::as_u64)
                        .unwrap_or(0) as usize;
                    if let Some(item) = object.get("item").and_then(Value::as_object) {
                        if item.get("type").and_then(Value::as_str) == Some("function_call") {
                            tools.insert(
                                index,
                                (
                                    item.get("call_id")
                                        .and_then(Value::as_str)
                                        .unwrap_or("")
                                        .to_string(),
                                    item.get("name")
                                        .and_then(Value::as_str)
                                        .unwrap_or("")
                                        .to_string(),
                                    String::new(),
                                ),
                            );
                        }
                    }
                }
                "response.function_call_arguments.delta" => {
                    let index = object
                        .get("output_index")
                        .and_then(Value::as_u64)
                        .unwrap_or(0) as usize;
                    if let Some(tool) = tools.get_mut(&index) {
                        tool.2
                            .push_str(object.get("delta").and_then(Value::as_str).unwrap_or(""));
                    }
                }
                "response.output_text.delta" => view
                    .text
                    .push_str(object.get("delta").and_then(Value::as_str).unwrap_or("")),
                "response.reasoning_summary_text.delta" => view
                    .thinking
                    .push_str(object.get("delta").and_then(Value::as_str).unwrap_or("")),
                _ => {}
            }
        }
        view.tools = tools.into_values().collect();
        view
    }

    fn view(protocol: Protocol, frames: &[Vec<u8>]) -> View {
        let events = translated_events(frames);
        match protocol {
            Protocol::OpenAiChat => chat_view(&events),
            Protocol::OpenAiResponses => responses_view(&events),
            Protocol::AnthropicMessages => messages_view(&events),
            Protocol::Gemini | Protocol::Ollama => View::default(),
        }
    }

    #[test]
    fn text_usage_and_terminal_cross_all_six_pairs() {
        let chat = concat!(
            "data: {\"id\":\"chatcmpl-up\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"wire-large\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"alpha \"},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"omega\"},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
            "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7}}\n\n",
            "data: [DONE]\n\n"
        );
        let messages = concat!(
            "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_up\",\"model\":\"wire-large\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":11,\"cache_creation_input_tokens\":0,\"cache_read_input_tokens\":0,\"output_tokens\":7}}}\n\n",
            "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
            "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"alpha \"}}\n\n",
            "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"omega\"}}\n\n",
            "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
            "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":11,\"cache_creation_input_tokens\":0,\"cache_read_input_tokens\":0,\"output_tokens\":7}}\n\n",
            "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
        );
        let responses = concat!(
            "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_up\",\"object\":\"response\",\"model\":\"wire-large\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
            "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n",
            "event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n",
            "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"delta\":\"alpha \"}\n\n",
            "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"delta\":\"omega\"}\n\n",
            "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"text\":\"alpha omega\"}\n\n",
            "event: response.content_part.done\ndata: {\"type\":\"response.content_part.done\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"alpha omega\",\"annotations\":[]}}\n\n",
            "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"alpha omega\",\"annotations\":[]}]}}\n\n",
            "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_up\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"wire-large\",\"output\":[{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"alpha omega\",\"annotations\":[]}]}],\"usage\":{\"input_tokens\":11,\"output_tokens\":7}}}\n\n"
        );
        for (from, wire) in [
            (Protocol::OpenAiChat, chat),
            (Protocol::AnthropicMessages, messages),
            (Protocol::OpenAiResponses, responses),
        ] {
            for to in [
                Protocol::OpenAiChat,
                Protocol::OpenAiResponses,
                Protocol::AnthropicMessages,
            ] {
                if from == to {
                    continue;
                }
                let (frames, semantic, terminal) = translate(from, to, wire);
                assert!(semantic, "{from:?}->{to:?} never committed");
                assert!(terminal, "{from:?}->{to:?} never terminated");
                let v = view(to, &frames);
                assert_eq!(v.text, "alpha omega", "{from:?}->{to:?}");
                assert_eq!(v.model, "build", "{from:?}->{to:?}");
                // The source's stop reason is translated, not copied: Responses reports
                // a status, Messages an Anthropic stop reason, Chat a finish reason.
                let expected_finish = match to {
                    Protocol::OpenAiChat => "stop",
                    Protocol::OpenAiResponses => "completed",
                    Protocol::AnthropicMessages => "end_turn",
                    Protocol::Gemini | Protocol::Ollama => unreachable!(),
                };
                assert_eq!(v.finish, expected_finish, "{from:?}->{to:?}");
                let expected_input = 11;
                let expected_output = 7;
                match to {
                    Protocol::OpenAiChat => {
                        let usage = v.usage.unwrap();
                        assert_eq!(usage["prompt_tokens"], expected_input);
                        assert_eq!(usage["completion_tokens"], expected_output);
                    }
                    Protocol::OpenAiResponses => {
                        let usage = v.usage.unwrap();
                        assert_eq!(usage["input_tokens"], expected_input);
                        assert_eq!(usage["output_tokens"], expected_output);
                    }
                    Protocol::AnthropicMessages => {
                        let usage = v.usage.unwrap();
                        assert_eq!(usage["input_tokens"], expected_input);
                        assert_eq!(usage["output_tokens"], expected_output);
                    }
                    Protocol::Gemini | Protocol::Ollama => unreachable!(),
                }
            }
        }
    }

    #[test]
    fn source_cache_write_moves_out_of_streamed_messages_input() {
        let chat = concat!(
            "data: {\"id\":\"chatcmpl-up\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"wire-large\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\n",
            "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":9,\"prompt_tokens_details\":{\"cached_tokens\":25,\"cache_write_tokens\":40}}}\n\n",
            "data: [DONE]\n\n"
        );
        let (frames, _, _) = translate(Protocol::OpenAiChat, Protocol::AnthropicMessages, chat);
        let usage = view(Protocol::AnthropicMessages, &frames)
            .usage
            .expect("translated messages usage");
        assert_eq!(usage["input_tokens"], 35);
        assert_eq!(usage["cache_creation_input_tokens"], 40);
        assert_eq!(usage["cache_read_input_tokens"], 25);
        assert_eq!(usage["output_tokens"], 9);

        let alias_chat = concat!(
            "data: {\"id\":\"chatcmpl-up\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"wire-large\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\n",
            "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":9,\"cache_creation_input_tokens\":12,\"prompt_tokens_details\":{\"cache_creation_input_tokens\":7,\"cache_write_tokens\":9}}}\n\n",
            "data: [DONE]\n\n"
        );
        let (frames, _, _) = translate(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            alias_chat,
        );
        let usage = view(Protocol::AnthropicMessages, &frames)
            .usage
            .expect("translated messages usage");
        assert_eq!(usage["cache_creation_input_tokens"], 12);
        assert_eq!(usage["input_tokens"], 88);

        let responses = concat!(
            "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_up\",\"object\":\"response\",\"model\":\"wire-large\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
            "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n",
            "event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n",
            "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"delta\":\"x\"}\n\n",
            "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"text\":\"x\"}\n\n",
            "event: response.content_part.done\ndata: {\"type\":\"response.content_part.done\",\"item_id\":\"msg_up\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"x\",\"annotations\":[]}}\n\n",
            "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"x\",\"annotations\":[]}]}}\n\n",
            "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_up\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"wire-large\",\"output\":[{\"type\":\"message\",\"id\":\"msg_up\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"x\",\"annotations\":[]}]}],\"usage\":{\"input_tokens\":100,\"output_tokens\":9,\"input_tokens_details\":{\"cached_tokens\":25,\"cache_write_tokens\":40}}}}\n\n"
        );
        let (frames, _, _) = translate(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            responses,
        );
        let usage = view(Protocol::AnthropicMessages, &frames)
            .usage
            .expect("translated messages usage");
        assert_eq!(usage["input_tokens"], 35);
        assert_eq!(usage["cache_creation_input_tokens"], 40);
        assert_eq!(usage["cache_read_input_tokens"], 25);
        assert_eq!(usage["output_tokens"], 9);
    }

    #[test]
    fn converted_chat_stream_reobserves_the_full_cache_usage() {
        let chat = chat_completed_wire(
            r#"{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":25,"cache_write_tokens":40}}"#,
        );
        let (frames, _, _) = translate(Protocol::OpenAiChat, Protocol::AnthropicMessages, &chat);
        let wire = Bytes::from(frames.concat());
        let usage = crate::observer::observe_bytes(
            Protocol::AnthropicMessages,
            crate::observer::BodyKind::Stream,
            &wire,
        );
        assert_eq!(usage.input, Some(100));
        assert_eq!(usage.cached_read, Some(25));
        assert_eq!(usage.cache_write, Some(40));
        assert_eq!(usage.output, Some(9));
    }

    #[test]
    fn malformed_new_nested_cache_write_detail_does_not_fail_stream_conversion() {
        let chat_bad_alias = chat_completed_wire(
            r#"{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":25,"cache_creation_input_tokens":"bad","cache_write_tokens":40}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiChat, &chat_bad_alias);
        assert_eq!(usage["input_tokens"], 35);
        assert_eq!(usage["cache_creation_input_tokens"], 40);
        assert_eq!(usage["cache_read_input_tokens"], 25);

        let chat_bad = chat_completed_wire(
            r#"{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":25,"cache_write_tokens":"bad"}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiChat, &chat_bad);
        assert_eq!(usage["input_tokens"], 75);
        assert_eq!(usage["cache_read_input_tokens"], 25);
        assert!(usage.get("cache_creation_input_tokens").is_none());

        let responses_bad = responses_completed_wire(
            r#"{"input_tokens":100,"output_tokens":9,"input_tokens_details":{"cached_tokens":25,"cache_write_tokens":"bad"}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiResponses, &responses_bad);
        assert_eq!(usage["input_tokens"], 75);
        assert_eq!(usage["cache_read_input_tokens"], 25);
        assert!(usage.get("cache_creation_input_tokens").is_none());

        let responses_bad_alias = responses_completed_wire(
            r#"{"input_tokens":100,"output_tokens":9,"cache_creation_input_tokens":40,"input_tokens_details":{"cached_tokens":25,"cache_write_tokens":"bad"}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiResponses, &responses_bad_alias);
        assert_eq!(usage["input_tokens"], 35);
        assert_eq!(usage["cache_creation_input_tokens"], 40);
        assert_eq!(usage["cache_read_input_tokens"], 25);
    }

    #[test]
    fn responses_documented_nested_cache_write_wins_over_the_legacy_top_level_zero() {
        let nested = responses_completed_wire(
            r#"{"input_tokens":100,"output_tokens":9,"cache_creation_input_tokens":0,"input_tokens_details":{"cached_tokens":25,"cache_write_tokens":40}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiResponses, &nested);
        assert_eq!(usage["input_tokens"], 35);
        assert_eq!(usage["cache_creation_input_tokens"], 40);
        assert_eq!(usage["cache_read_input_tokens"], 25);

        let legacy_only = responses_completed_wire(
            r#"{"input_tokens":100,"output_tokens":9,"cache_creation_input_tokens":0,"input_tokens_details":{"cached_tokens":25}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiResponses, &legacy_only);
        assert_eq!(usage["input_tokens"], 75);
        assert_eq!(usage["cache_creation_input_tokens"], 0);
        assert_eq!(usage["cache_read_input_tokens"], 25);
    }

    #[test]
    fn incompatible_cache_write_split_does_not_inflate_the_streamed_source_total() {
        let chat = chat_completed_wire(
            r#"{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":80,"cache_write_tokens":30}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiChat, &chat);
        assert_eq!(usage["input_tokens"], 20);
        assert_eq!(usage["cache_read_input_tokens"], 80);
        assert!(usage.get("cache_creation_input_tokens").is_none());
        assert_eq!(usage["output_tokens"], 9);

        let responses = responses_completed_wire(
            r#"{"input_tokens":100,"output_tokens":9,"input_tokens_details":{"cached_tokens":80,"cache_write_tokens":30}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiResponses, &responses);
        assert_eq!(usage["input_tokens"], 20);
        assert_eq!(usage["cache_read_input_tokens"], 80);
        assert!(usage.get("cache_creation_input_tokens").is_none());
        assert_eq!(usage["output_tokens"], 9);

        let zero_remaining = responses_completed_wire(
            r#"{"input_tokens":100,"output_tokens":9,"input_tokens_details":{"cached_tokens":70,"cache_write_tokens":30}}"#,
        );
        let usage = messages_usage_of(Protocol::OpenAiResponses, &zero_remaining);
        assert_eq!(usage["input_tokens"], 0);
        assert_eq!(usage["cache_read_input_tokens"], 70);
        assert_eq!(usage["cache_creation_input_tokens"], 30);

        let late_write = concat!(
            "data: {\"id\":\"chatcmpl-up\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"wire-large\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"x\"},\"finish_reason\":\"stop\"}]}\n\n",
            "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":9,\"prompt_tokens_details\":{\"cached_tokens\":80}}}\n\n",
            "data: {\"choices\":[],\"usage\":{\"prompt_tokens_details\":{\"cache_write_tokens\":30}}}\n\n",
            "data: [DONE]\n\n"
        );
        let usage = messages_usage_of(Protocol::OpenAiChat, late_write);
        assert_eq!(usage["input_tokens"], 20);
        assert_eq!(usage["cache_read_input_tokens"], 80);
        assert!(usage.get("cache_creation_input_tokens").is_none());
        assert_eq!(usage["output_tokens"], 9);
    }

    fn chat_tool(id: &str, name: &str, arguments: &str, index: usize) -> String {
        format!(
            "{{\"index\":{index},\"id\":\"{id}\",\"type\":\"function\",\"function\":{{\"name\":\"{name}\",\"arguments\":\"{arguments}\"}}}}"
        )
    }

    #[test]
    fn interleaved_chat_tool_fragments_convert_without_parsing_early() {
        let mut wire = String::from(
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n",
        );
        wire.push_str(&format!(
            "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"tool_calls\":[{}]}},\"finish_reason\":null}}]}}\n\n",
            chat_tool("call_a", "read_file", "", 0)
        ));
        wire.push_str(&format!(
            "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"tool_calls\":[{}]}},\"finish_reason\":null}}]}}\n\n",
            chat_tool("", "", "{\\\"path\\\":\\\"", 0)
        ));
        wire.push_str(&format!(
            "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"tool_calls\":[{}]}},\"finish_reason\":null}}]}}\n\n",
            chat_tool("call_b", "list_dir", "{\\\"dir\\\":\\\"", 1)
        ));
        wire.push_str(&format!(
            "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"tool_calls\":[{}]}},\"finish_reason\":null}}]}}\n\n",
            chat_tool("", "", "a.txt\\\"}", 0)
        ));
        wire.push_str(&format!(
            "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"tool_calls\":[{}]}},\"finish_reason\":null}}]}}\n\n",
            chat_tool("", "", "/\\\"}", 1)
        ));
        wire.push_str(
            "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
        );
        wire.push_str(
            "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\n",
        );
        wire.push_str("data: [DONE]\n\n");

        for to in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
            let (frames, semantic, terminal) = translate(Protocol::OpenAiChat, to, &wire);
            assert!(semantic);
            assert!(terminal);
            let v = view(to, &frames);
            assert_eq!(v.text, "");
            assert_eq!(
                v.tools,
                vec![
                    (
                        "call_a".to_string(),
                        "read_file".to_string(),
                        "{\"path\":\"a.txt\"}".to_string()
                    ),
                    (
                        "call_b".to_string(),
                        "list_dir".to_string(),
                        "{\"dir\":\"/\"}".to_string()
                    ),
                ],
                "{to:?}"
            );
            match to {
                Protocol::AnthropicMessages => {
                    assert_eq!(v.finish, "tool_use");
                    let usage = v.usage.unwrap();
                    assert_eq!(usage["input_tokens"], 3);
                    assert_eq!(usage["output_tokens"], 4);
                }
                Protocol::OpenAiResponses => {
                    assert_eq!(v.finish, "completed");
                    let usage = v.usage.unwrap();
                    assert_eq!(usage["input_tokens"], 3);
                    assert_eq!(usage["output_tokens"], 4);
                }
                Protocol::OpenAiChat | Protocol::Gemini | Protocol::Ollama => unreachable!(),
            }
        }
    }

    #[test]
    fn long_interleaved_argument_fragments_keep_order_and_content() {
        let mut wire = String::from(
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
        );
        wire.push_str(&format!(
            "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"tool_calls\":[{}]}},\"finish_reason\":null}}]}}\n\n",
            chat_tool("call_a", "alpha", "", 0)
        ));
        wire.push_str(&format!(
            "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"tool_calls\":[{}]}},\"finish_reason\":null}}]}}\n\n",
            chat_tool("call_b", "beta", "", 1)
        ));
        // 500 interleaved fragments: A, B, A, B, ... No JSON parse happens
        // until a target needs the complete object.
        for step in 0..500 {
            let (index, id, piece) = if step % 2 == 0 {
                (0, "A", format!("{step},"))
            } else {
                (1, "B", format!("-{step},"))
            };
            let call = format!("{{\"index\":{index},\"function\":{{\"arguments\":\"{piece}\"}}}}");
            wire.push_str(&format!(
                "data: {{\"choices\":[{{\"index\":0,\"delta\":{{\"tool_calls\":[{call}]}},\"finish_reason\":null}}]}}\n\n"
            ));
            let _ = id;
        }
        wire.push_str(
            "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
        );
        wire.push_str("data: [DONE]\n\n");

        for to in [Protocol::AnthropicMessages, Protocol::OpenAiResponses] {
            let (frames, _, terminal) = translate(Protocol::OpenAiChat, to, &wire);
            assert!(terminal);
            let v = view(to, &frames);
            assert_eq!(v.tools.len(), 2);
            assert_eq!(v.tools[0].0, "call_a");
            assert_eq!(v.tools[0].1, "alpha");
            assert_eq!(v.tools[1].0, "call_b");
            assert_eq!(v.tools[1].1, "beta");
            assert!(
                v.tools[0].2.starts_with("0,2,4,"),
                "A fragments stayed in order"
            );
            assert!(
                v.tools[1].2.starts_with("-1,-3,-5,"),
                "B fragments stayed in order"
            );
        }
    }

    #[test]
    fn messages_thinking_text_tool_and_cache_usage_cross_to_chat_and_responses() {
        let wire = concat!(
            "event: message_start\n",
            "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"up\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":5,\"cache_read_input_tokens\":100,\"output_tokens\":1}}}\n\n",
            "event: content_block_start\n",
            "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n",
            "event: content_block_delta\n",
            "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan \"}}\n\n",
            "event: content_block_delta\n",
            "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"carefully\"}}\n\n",
            "event: content_block_stop\n",
            "data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
            "event: content_block_start\n",
            "data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
            "event: content_block_delta\n",
            "data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"answer\"}}\n\n",
            "event: content_block_stop\n",
            "data: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
            "event: content_block_start\n",
            "data: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_x\",\"name\":\"search\",\"input\":{}}}\n\n",
            "event: content_block_delta\n",
            "data: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"q\\\":\\\"\"}}\n\n",
            "event: content_block_delta\n",
            "data: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"rust\\\"}\"}}\n\n",
            "event: content_block_stop\n",
            "data: {\"type\":\"content_block_stop\",\"index\":2}\n\n",
            "event: message_delta\n",
            "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":10,\"output_tokens\":42}}\n\n",
            "event: message_stop\n",
            "data: {\"type\":\"message_stop\"}\n\n"
        );

        let (frames, semantic, terminal) =
            translate(Protocol::AnthropicMessages, Protocol::OpenAiChat, wire);
        assert!(semantic && terminal);
        let chat = view(Protocol::OpenAiChat, &frames);
        assert_eq!(chat.thinking, "plan carefully");
        assert_eq!(chat.text, "answer");
        assert_eq!(chat.finish, "stop");
        assert_eq!(
            chat.tools,
            vec![(
                "toolu_x".to_string(),
                "search".to_string(),
                "{\"q\":\"rust\"}".to_string()
            )]
        );
        let usage = chat.usage.unwrap();
        assert_eq!(usage["prompt_tokens"], 115);
        assert_eq!(usage["completion_tokens"], 42);
        assert_eq!(usage["prompt_tokens_details"]["cached_tokens"], 100);
        // Cache-write tokens are included in prompt_tokens; Chat has no
        // separate standard counter for them.

        let (frames, semantic, terminal) =
            translate(Protocol::AnthropicMessages, Protocol::OpenAiResponses, wire);
        assert!(semantic && terminal);
        let responses = view(Protocol::OpenAiResponses, &frames);
        assert_eq!(responses.thinking, "plan carefully");
        assert_eq!(responses.text, "answer");
        assert_eq!(responses.finish, "completed");
        assert_eq!(
            responses.tools,
            vec![(
                "toolu_x".to_string(),
                "search".to_string(),
                "{\"q\":\"rust\"}".to_string()
            )]
        );
        let usage = responses.usage.unwrap();
        assert_eq!(usage["input_tokens"], 115);
        assert_eq!(usage["output_tokens"], 42);
        assert_eq!(usage["input_tokens_details"]["cached_tokens"], 100);
    }

    #[test]
    fn responses_reasoning_and_interleaved_tools_cross_to_chat_and_messages() {
        let wire = concat!(
            "event: response.created\n",
            "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"model\":\"up\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
            "event: response.output_item.added\n",
            "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n",
            "event: response.content_part.added\n",
            "data: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\",\"annotations\":[]}}\n\n",
            "event: response.output_text.delta\n",
            "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello \"}\n\n",
            "event: response.output_item.added\n",
            "data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[]}}\n\n",
            "event: response.reasoning_summary_text.delta\n",
            "data: {\"type\":\"response.reasoning_summary_text.delta\",\"item_id\":\"rs_1\",\"output_index\":1,\"summary_index\":0,\"delta\":\"think \"}\n\n",
            "event: response.reasoning_summary_text.done\n",
            "data: {\"type\":\"response.reasoning_summary_text.done\",\"item_id\":\"rs_1\",\"output_index\":1,\"summary_index\":0,\"text\":\"think \"}\n\n",
            "event: response.reasoning_summary_part.done\n",
            "data: {\"type\":\"response.reasoning_summary_part.done\",\"item_id\":\"rs_1\",\"output_index\":1,\"summary_index\":0,\"part\":{\"type\":\"summary_text\",\"text\":\"think \"}}\n\n",
            "event: response.output_item.done\n",
            "data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"think \"}]}}\n\n",
            "event: response.output_text.delta\n",
            "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"world\"}\n\n",
            "event: response.output_item.added\n",
            "data: {\"type\":\"response.output_item.added\",\"output_index\":2,\"item\":{\"type\":\"function_call\",\"id\":\"fc_a\",\"call_id\":\"call_a\",\"name\":\"alpha\",\"arguments\":\"\",\"status\":\"in_progress\"}}\n\n",
            "event: response.function_call_arguments.delta\n",
            "data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_a\",\"output_index\":2,\"delta\":\"{\\\"x\\\":\"}\n\n",
            "event: response.output_item.added\n",
            "data: {\"type\":\"response.output_item.added\",\"output_index\":3,\"item\":{\"type\":\"function_call\",\"id\":\"fc_b\",\"call_id\":\"call_b\",\"name\":\"beta\",\"arguments\":\"\",\"status\":\"in_progress\"}}\n\n",
            "event: response.function_call_arguments.delta\n",
            "data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_a\",\"output_index\":2,\"delta\":\"1}\"}\n\n",
            "event: response.function_call_arguments.delta\n",
            "data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_b\",\"output_index\":3,\"delta\":\"{\\\"y\\\":2}\"}\n\n",
            "event: response.function_call_arguments.done\n",
            "data: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_a\",\"output_index\":2,\"arguments\":\"{\\\"x\\\":1}\"}\n\n",
            "event: response.function_call_arguments.done\n",
            "data: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_b\",\"output_index\":3,\"arguments\":\"{\\\"y\\\":2}\"}\n\n",
            "event: response.output_text.done\n",
            "data: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":\"hello world\"}\n\n",
            "event: response.content_part.done\n",
            "data: {\"type\":\"response.content_part.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"hello world\",\"annotations\":[]}}\n\n",
            "event: response.output_item.done\n",
            "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello world\",\"annotations\":[]}]}}\n\n",
            "event: response.completed\n",
            "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"up\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello world\",\"annotations\":[]}]},{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"think \"}]},{\"type\":\"function_call\",\"id\":\"fc_a\",\"call_id\":\"call_a\",\"name\":\"alpha\",\"arguments\":\"{\\\"x\\\":1}\",\"status\":\"completed\"},{\"type\":\"function_call\",\"id\":\"fc_b\",\"call_id\":\"call_b\",\"name\":\"beta\",\"arguments\":\"{\\\"y\\\":2}\",\"status\":\"completed\"}],\"usage\":{\"input_tokens\":20,\"input_tokens_details\":{\"cached_tokens\":5},\"output_tokens\":9,\"output_tokens_details\":{\"reasoning_tokens\":3}}}}\n\n"
        );

        let expected_tools = vec![
            (
                "call_a".to_string(),
                "alpha".to_string(),
                "{\"x\":1}".to_string(),
            ),
            (
                "call_b".to_string(),
                "beta".to_string(),
                "{\"y\":2}".to_string(),
            ),
        ];

        let (frames, semantic, terminal) =
            translate(Protocol::OpenAiResponses, Protocol::OpenAiChat, wire);
        assert!(semantic && terminal);
        let chat = view(Protocol::OpenAiChat, &frames);
        assert_eq!(chat.text, "hello world");
        assert_eq!(chat.thinking, "think ");
        assert_eq!(chat.finish, "tool_calls");
        assert_eq!(chat.tools, expected_tools);
        let usage = chat.usage.unwrap();
        assert_eq!(usage["prompt_tokens"], 20);
        assert_eq!(usage["completion_tokens"], 9);
        assert_eq!(usage["prompt_tokens_details"]["cached_tokens"], 5);
        assert_eq!(usage["completion_tokens_details"]["reasoning_tokens"], 3);

        let (frames, semantic, terminal) =
            translate(Protocol::OpenAiResponses, Protocol::AnthropicMessages, wire);
        assert!(semantic && terminal);
        let messages = view(Protocol::AnthropicMessages, &frames);
        assert_eq!(messages.text, "hello world");
        assert_eq!(messages.thinking, "think ");
        assert_eq!(messages.finish, "tool_use");
        assert_eq!(messages.tools, expected_tools);
        let usage = messages.usage.unwrap();
        assert_eq!(usage["input_tokens"], 15);
        assert_eq!(usage["cache_read_input_tokens"], 5);
        assert_eq!(usage["output_tokens"], 9);
    }

    #[test]
    fn messages_target_emits_text_tool_text_as_three_ordered_blocks() {
        let wire = concat!(
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A\"},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"alpha\",\"arguments\":\"\"}}]},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"x\\\":\"}}]},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1}\"}}]},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"B\"},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
            "data: [DONE]\n\n"
        );
        let (frames, semantic, terminal) =
            translate(Protocol::OpenAiChat, Protocol::AnthropicMessages, wire);
        assert!(semantic && terminal);
        let events = translated_events(&frames);
        assert_eq!(
            messages_blocks(&events),
            vec![
                ("text".to_string(), "A".to_string()),
                ("tool_use".to_string(), "{\"x\":1}".to_string()),
                ("text".to_string(), "B".to_string()),
            ],
            "a later text block must not move the completed tool call after it"
        );
    }

    #[test]
    fn messages_target_true_interleaving_keeps_fifo_and_delta_boundaries_for_chat() {
        let wire = [
            chat_role(),
            chat_tool_call(0, "call_a", "alpha", ""),
            chat_tool_call(1, "call_b", "beta", ""),
            chat_tool_call(0, "", "", "a1"),
            chat_tool_call(1, "", "", "b1"),
            chat_tool_call(0, "", "", "a2"),
            chat_finish("tool_calls"),
            "data: [DONE]\n\n".to_string(),
        ]
        .join("");
        let (frames, semantic, terminal) =
            translate(Protocol::OpenAiChat, Protocol::AnthropicMessages, &wire);
        assert!(semantic && terminal);
        let trace = messages_trace(&translated_events(&frames));
        assert_eq!(
            trace,
            vec![
                "start:0:tool_use:call_a",
                "delta:0:input_json_delta:a1",
                "delta:0:input_json_delta:a2",
                "stop:0",
                "start:1:tool_use:call_b",
                "delta:1:input_json_delta:b1",
                "stop:1",
            ],
            "A starts first and streams immediately; B waits whole for A to end"
        );
    }

    #[test]
    fn messages_target_true_interleaving_keeps_fifo_and_delta_boundaries_for_responses() {
        let wire = [
            response_created(),
            response_function_added("fc_a", "call_a", "alpha", 0),
            response_function_added("fc_b", "call_b", "beta", 1),
            response_args_delta("fc_a", 0, "a1"),
            response_args_delta("fc_b", 1, "b1"),
            response_args_delta("fc_a", 0, "a2"),
            response_args_done("fc_a", 0, "a1a2"),
            response_args_done("fc_b", 1, "b1"),
            response_completed(json!([
                function_item("fc_a", "call_a", "alpha", "a1a2"),
                function_item("fc_b", "call_b", "beta", "b1"),
            ])),
        ]
        .join("");
        let (frames, semantic, terminal) = translate(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &wire,
        );
        assert!(semantic && terminal);
        let trace = messages_trace(&translated_events(&frames));
        assert_eq!(
            trace,
            vec![
                "start:0:tool_use:call_a",
                "delta:0:input_json_delta:a1",
                "delta:0:input_json_delta:a2",
                "stop:0",
                "start:1:tool_use:call_b",
                "delta:1:input_json_delta:b1",
                "stop:1",
            ],
            "Responses output item identity keeps A's deltas with A and B's with B"
        );
    }

    #[test]
    fn messages_target_holds_later_text_behind_an_earlier_tool() {
        let wire = [
            chat_role(),
            chat_text("pre"),
            chat_tool_call(0, "call_a", "alpha", ""),
            chat_tool_call(0, "", "", "{}"),
            chat_text("post"),
            chat_finish("tool_calls"),
            "data: [DONE]\n\n".to_string(),
        ]
        .join("");
        let (frames, semantic, terminal) =
            translate(Protocol::OpenAiChat, Protocol::AnthropicMessages, &wire);
        assert!(semantic && terminal);
        let trace = messages_trace(&translated_events(&frames));
        assert_eq!(
            trace,
            vec![
                "start:0:text:",
                "delta:0:text_delta:pre",
                "stop:0",
                "start:1:tool_use:call_a",
                "delta:1:input_json_delta:{}",
                "stop:1",
                "start:2:text:",
                "delta:2:text_delta:post",
                "stop:2",
            ],
            "Chat cannot end a tool before its genuine finish reason, so later text waits"
        );

        let wire = [
            chat_role(),
            chat_tool_call(0, "call_a", "alpha", ""),
            chat_tool_call(0, "", "", "a1"),
            chat_text("mid"),
            chat_tool_call(0, "", "", "a2"),
            chat_finish("tool_calls"),
            "data: [DONE]\n\n".to_string(),
        ]
        .join("");
        let (frames, semantic, terminal) =
            translate(Protocol::OpenAiChat, Protocol::AnthropicMessages, &wire);
        assert!(semantic && terminal);
        assert_eq!(
            messages_trace(&translated_events(&frames)),
            vec![
                "start:0:tool_use:call_a",
                "delta:0:input_json_delta:a1",
                "delta:0:input_json_delta:a2",
                "stop:0",
                "start:1:text:",
                "delta:1:text_delta:mid",
                "stop:1",
            ],
            "a text interlude must not close and reopen the tool ID"
        );

        let wire = [
            response_created(),
            response_message_added("msg_0", 0),
            response_text_delta("msg_0", 0, "pre"),
            response_function_added("fc_a", "call_a", "alpha", 1),
            response_args_delta("fc_a", 1, "{}"),
            response_text_delta("msg_0", 0, "post"),
            response_output_item_done(json!({
                "type": "message", "id": "msg_0", "status": "completed",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "prepost", "annotations": []}],
            })),
            response_args_done("fc_a", 1, "{}"),
            response_completed(json!([
                {
                    "type": "message", "id": "msg_0", "status": "completed",
                    "role": "assistant",
                    "content": [{"type": "output_text", "text": "prepost", "annotations": []}],
                },
                function_item("fc_a", "call_a", "alpha", "{}"),
            ])),
        ]
        .join("");
        let (frames, semantic, terminal) = translate(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &wire,
        );
        assert!(semantic && terminal);
        let trace = messages_trace(&translated_events(&frames));
        assert_eq!(
            trace,
            vec![
                "start:0:text:",
                "delta:0:text_delta:pre",
                "delta:0:text_delta:post",
                "stop:0",
                "start:1:tool_use:call_a",
                "delta:1:input_json_delta:{}",
                "stop:1",
            ],
            "an active text item keeps streaming while a later tool waits for its end"
        );
    }

    #[test]
    fn messages_target_does_not_promote_held_blocks_on_eof() {
        let wire = [
            chat_role(),
            chat_tool_call(0, "call_a", "alpha", ""),
            chat_tool_call(1, "call_b", "beta", ""),
            chat_tool_call(0, "", "", "a1"),
        ]
        .join("");
        let mut translator = StreamTranslator::new(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "build",
            "resp_test",
        );
        let (frames, semantic, terminal) = push_wire(&mut translator, &wire).unwrap();
        assert!(semantic, "the open block's own output is still a commit");
        assert!(!terminal, "EOF is not a source terminal");
        let trace = messages_trace(&translated_events(&frames));
        assert_eq!(
            trace,
            vec!["start:0:tool_use:call_a", "delta:0:input_json_delta:a1",],
            "B must stay hidden until a genuine end"
        );
    }

    #[test]
    fn same_protocol_messages_stream_preserves_block_order_and_boundaries() {
        let wire = concat!(
            "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"up\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n",
            "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n",
            "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan\"}}\n\n",
            "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig\"}}\n\n",
            "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
            "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
            "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
            "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
            "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_x\",\"name\":\"search\",\"input\":{}}}\n\n",
            "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n",
            "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n",
            "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":3}}\n\n",
            "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
        );
        let (frames, semantic, terminal) = translate(
            Protocol::AnthropicMessages,
            Protocol::AnthropicMessages,
            wire,
        );
        assert!(semantic && terminal);
        assert_eq!(
            messages_trace(&translated_events(&frames)),
            vec![
                "start:0:thinking:",
                "delta:0:thinking_delta:plan",
                "delta:0:signature_delta:sig",
                "stop:0",
                "start:1:text:",
                "delta:1:text_delta:hi",
                "stop:1",
                "start:2:tool_use:toolu_x",
                "delta:2:input_json_delta:{}",
                "stop:2",
            ]
        );
    }

    fn chat_waiting_tool(args: &str) -> String {
        [
            chat_role(),
            chat_tool_call(0, "call_a", "alpha", ""),
            chat_tool_call(1, "call_b", "beta", ""),
            chat_tool_call(1, "", "", args),
        ]
        .join("")
    }

    fn chat_end_translator() -> String {
        [chat_finish("tool_calls"), "data: [DONE]\n\n".to_string()].join("")
    }

    #[test]
    fn interleave_waiting_tool_limit_is_typed_exact_and_released() {
        let at_limit = "x".repeat(8);
        let budget = Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES));
        let mut translator = StreamTranslator::with_limits(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "build",
            "resp_test",
            8,
            budget.clone(),
        );
        push_wire(&mut translator, &chat_waiting_tool(&at_limit)).unwrap();
        assert!(budget.used() > 0, "the waiting fragment is reserved");
        let error = push_wire(&mut translator, &chat_tool_call(1, "", "", "x")).unwrap_err();
        assert!(error.is_interleave_buffer_overflow());
        assert_eq!(
            budget.used(),
            0,
            "a failed stream releases reservations immediately"
        );
        drop(translator);

        let budget = Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES));
        let mut translator = StreamTranslator::with_limits(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "build",
            "resp_test",
            8,
            budget.clone(),
        );
        push_wire(&mut translator, &chat_waiting_tool(&at_limit)).unwrap();
        push_wire(&mut translator, &chat_end_translator()).unwrap();
        assert_eq!(budget.used(), 0, "promotion releases the reservation");

        let over = "x".repeat(9);
        let budget = Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES));
        let error = run_with_limits(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &chat_waiting_tool(&over),
            8,
            budget.clone(),
        )
        .unwrap_err();
        assert!(error.is_interleave_buffer_overflow());
        assert_eq!(budget.used(), 0, "a failed stream releases on drop");

        let summed = [
            chat_role(),
            chat_tool_call(0, "call_a", "alpha", ""),
            chat_tool_call(1, "call_b", "beta", ""),
            chat_tool_call(2, "call_c", "gamma", ""),
            chat_tool_call(1, "", "", "12345"),
            chat_tool_call(2, "", "", "6789"),
        ]
        .join("");
        let error = run_with_limits(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            &summed,
            8,
            Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES)),
        )
        .unwrap_err();
        assert!(
            error.is_interleave_buffer_overflow(),
            "waiting tool bytes are summed per stream"
        );
    }

    #[test]
    fn shared_in_flight_budget_contends_and_releases() {
        let args = "x".repeat(2000);
        let wire = chat_waiting_tool(&args);
        let budget = Arc::new(InFlightByteBudget::new(4096));
        let mut first = StreamTranslator::with_limits(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "build",
            "resp_test",
            2 * 1024 * 1024,
            budget.clone(),
        );
        push_wire(&mut first, &wire).unwrap();
        let reserved = budget.used();
        assert!(reserved > 0);

        let mut second = StreamTranslator::with_limits(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "build",
            "resp_test_2",
            2 * 1024 * 1024,
            budget.clone(),
        );
        let error = push_wire(&mut second, &wire).unwrap_err();
        assert!(
            error.is_interleave_buffer_overflow(),
            "the shared reservation must fail atomically when contended"
        );
        drop(second);
        drop(first);
        assert_eq!(budget.used(), 0, "drop releases both reservations");

        let mut retry = StreamTranslator::with_limits(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "build",
            "resp_test_3",
            2 * 1024 * 1024,
            budget.clone(),
        );
        push_wire(&mut retry, &wire).unwrap();
        assert_eq!(budget.used(), reserved);
        drop(retry);
        assert_eq!(budget.used(), 0);
    }

    #[test]
    fn shared_budget_counts_waiting_text_and_thinking() {
        for delta in [
            json!({"content": "x".repeat(200)}),
            json!({"reasoning_content": "x".repeat(200)}),
        ] {
            let wire = [
                chat_role(),
                chat_tool_call(0, "call_a", "alpha", ""),
                chat_frame(json!({
                    "choices": [{
                        "index": 0,
                        "delta": delta,
                        "finish_reason": null,
                    }],
                })),
            ]
            .join("");
            let budget = Arc::new(InFlightByteBudget::new(300));
            let error = run_with_limits(
                Protocol::OpenAiChat,
                Protocol::AnthropicMessages,
                &wire,
                2 * 1024 * 1024,
                budget.clone(),
            )
            .unwrap_err();
            assert!(
                error.is_interleave_buffer_overflow(),
                "waiting text and thinking payload is charged to the shared budget"
            );
            assert_eq!(budget.used(), 0);
        }
    }

    #[test]
    fn malformed_stream_releases_interleave_reservations() {
        let budget = Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES));
        let mut translator = StreamTranslator::with_limits(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            "build",
            "resp_test",
            8,
            budget.clone(),
        );
        push_wire(&mut translator, &chat_waiting_tool("12345678")).unwrap();
        assert!(budget.used() > 0);
        let malformed = chat_frame(json!({
            "choices": [{"index": 0, "delta": {"content": 7}, "finish_reason": null}],
        }));
        let error = push_wire(&mut translator, &malformed).unwrap_err();
        assert!(!error.is_interleave_buffer_overflow());
        assert_eq!(
            budget.used(),
            0,
            "a malformed frame releases reservations immediately"
        );
        drop(translator);
        assert_eq!(budget.used(), 0);
    }

    #[test]
    fn responses_arguments_are_validated_without_a_redundant_one_mib_copy() {
        let big = "x".repeat(1024 * 1024 + 16);
        let mut events: Vec<(Option<&str>, Value)> = vec![
            (
                Some("response.created"),
                json!({
                    "type": "response.created",
                    "response": {
                        "id": "r", "object": "response", "model": "wire",
                        "status": "in_progress", "output": [],
                    },
                }),
            ),
            (
                Some("response.output_item.added"),
                json!({
                    "type": "response.output_item.added",
                    "output_index": 0,
                    "item": {
                        "type": "message", "id": "msg_hold",
                        "role": "assistant", "content": [],
                    },
                }),
            ),
            (
                Some("response.output_text.delta"),
                json!({
                    "type": "response.output_text.delta",
                    "item_id": "msg_hold", "output_index": 0,
                    "content_index": 0, "delta": "hold",
                }),
            ),
            (
                Some("response.output_item.added"),
                json!({
                    "type": "response.output_item.added",
                    "output_index": 1,
                    "item": {
                        "type": "function_call", "id": "fc_big", "call_id": "call_big",
                        "name": "store", "arguments": "", "status": "in_progress",
                    },
                }),
            ),
        ];
        // Keep each emitted downsteam delta below the test SseDecoder's line
        // bound while the source decoder's accumulated arguments exceed 1 MiB.
        for chunk in big.as_bytes().chunks(220_000) {
            let chunk = std::str::from_utf8(chunk).unwrap();
            events.push((
                Some("response.function_call_arguments.delta"),
                json!({
                    "type": "response.function_call_arguments.delta",
                    "item_id": "fc_big", "output_index": 1, "delta": chunk,
                }),
            ));
        }
        events.push((
            Some("response.function_call_arguments.done"),
            json!({
                "type": "response.function_call_arguments.done",
                "item_id": "fc_big", "output_index": 1, "arguments": &big,
            }),
        ));
        events.push((
            Some("response.output_item.done"),
            json!({
                "type": "response.output_item.done",
                "item": {
                    "type": "message", "id": "msg_hold", "status": "completed",
                    "role": "assistant",
                    "content": [{"type": "output_text", "text": "hold", "annotations": []}],
                },
            }),
        ));
        events.push((
            Some("response.completed"),
            json!({
                "type": "response.completed",
                "response": {
                    "id": "r", "object": "response", "status": "completed",
                    "model": "wire",
                    "output": [
                        {
                            "type": "message", "id": "msg_hold", "status": "completed",
                            "role": "assistant",
                            "content": [{"type": "output_text", "text": "hold", "annotations": []}],
                        },
                        function_item("fc_big", "call_big", "store", &big),
                    ],
                },
            }),
        ));
        let budget = Arc::new(InFlightByteBudget::new(4 * 1024 * 1024));
        let mut translator = StreamTranslator::with_limits(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            "build",
            "resp_test",
            2 * 1024 * 1024,
            budget.clone(),
        );
        let (frames, semantic, terminal) = push_values(&mut translator, &events).unwrap();
        assert!(semantic && terminal);
        assert_eq!(budget.used(), 0);
        let view = view(Protocol::AnthropicMessages, &frames);
        assert_eq!(view.tools.len(), 1);
        assert_eq!(view.tools[0].0, "call_big");
        assert_eq!(view.tools[0].2.len(), big.len());
    }

    #[test]
    fn responses_argument_closures_and_final_snapshot_stay_consistent() {
        let done_mismatch = [
            response_created(),
            response_function_added("fc_a", "call_a", "alpha", 0),
            response_args_delta("fc_a", 0, "ab"),
            response_args_done("fc_a", 0, "ad"),
        ]
        .join("");
        assert!(run(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &done_mismatch
        )
        .is_err());

        let snapshot_mismatch = [
            response_created(),
            response_function_added("fc_a", "call_a", "alpha", 0),
            response_args_delta("fc_a", 0, "ab"),
            response_args_done("fc_a", 0, "ab"),
            response_output_item_done(function_item("fc_a", "call_a", "alpha", "ad")),
        ]
        .join("");
        assert!(run(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            &snapshot_mismatch
        )
        .is_err());

        let late_delta = [
            response_created(),
            response_message_added("msg_0", 0),
            response_text_delta("msg_0", 0, "hold"),
            response_function_added("fc_a", "call_a", "alpha", 1),
            response_args_delta("fc_a", 1, "ab"),
            response_args_done("fc_a", 1, "ab"),
            response_args_delta("fc_a", 1, "c"),
        ]
        .join("");
        assert!(
            run(
                Protocol::OpenAiResponses,
                Protocol::AnthropicMessages,
                &late_delta
            )
            .is_err(),
            "a closed tool block must never be continued"
        );
    }

    fn responses_decoder_with_limit(limit: usize) -> ResponsesDecoder {
        ResponsesDecoder {
            retained: Retained::with_limit(limit),
            ..ResponsesDecoder::default()
        }
    }

    #[test]
    fn responses_decoder_retention_is_aggregate_across_items_and_metadata() {
        let created = json!({"type": "response.created"});
        let mut decoder = responses_decoder_with_limit(256);
        decoder.decode(Some("response.created"), &created).unwrap();
        decoder
            .decode(
                Some("response.output_item.added"),
                &json!({
                    "type": "response.output_item.added",
                    "item": {"type": "message", "id": "msg_1", "content": []},
                }),
            )
            .unwrap();
        let delta = "x".repeat(100);
        decoder
            .decode(
                Some("response.output_text.delta"),
                &json!({
                    "type": "response.output_text.delta",
                    "item_id": "msg_1",
                    "delta": delta,
                }),
            )
            .unwrap();
        let error = decoder
            .decode(
                Some("response.output_text.delta"),
                &json!({
                    "type": "response.output_text.delta",
                    "item_id": "msg_1",
                    "delta": delta,
                }),
            )
            .unwrap_err();
        assert!(error.to_string().contains("retained too much state"));
    }

    #[test]
    fn responses_decoder_charges_item_identities() {
        let created = json!({"type": "response.created"});
        let mut decoder = responses_decoder_with_limit(400);
        decoder.decode(Some("response.created"), &created).unwrap();
        let prefix = "i".repeat(100);
        decoder
            .decode(
                Some("response.output_item.added"),
                &json!({
                    "type": "response.output_item.added",
                    "item": {"type": "message", "id": format!("{prefix}a"), "content": []},
                }),
            )
            .unwrap();
        let error = decoder
            .decode(
                Some("response.output_item.added"),
                &json!({
                    "type": "response.output_item.added",
                    "item": {"type": "message", "id": format!("{prefix}b"), "content": []},
                }),
            )
            .unwrap_err();
        assert!(error.to_string().contains("retained too much state"));
    }

    #[test]
    fn responses_decoder_bounds_item_identities() {
        let created = json!({"type": "response.created"});
        let mut decoder = responses_decoder_with_limit(MAX_RESPONSES_DECODER_BYTES);
        decoder.decode(Some("response.created"), &created).unwrap();
        for index in 0..MAX_RETAINED_ITEMS {
            decoder
                .decode(
                    Some("response.output_item.added"),
                    &json!({
                        "type": "response.output_item.added",
                        "item": {
                            "type": "message",
                            "id": format!("msg_{index}"),
                            "content": [],
                        },
                    }),
                )
                .unwrap();
        }
        let error = decoder
            .decode(
                Some("response.output_item.added"),
                &json!({
                    "type": "response.output_item.added",
                    "item": {"type": "message", "id": "msg_overflow", "content": []},
                }),
            )
            .unwrap_err();
        assert!(error.to_string().contains("too many items"));
    }

    #[test]
    fn responses_encoder_retention_is_aggregate_across_output_channels() {
        let mut encoder = ResponsesEncoder::new(
            Protocol::OpenAiChat,
            "build",
            "resp_test",
            ToolNameMap::default(),
        );
        encoder.retained = Retained::with_limit(600);
        encoder.encode(Event::Start).unwrap();
        encoder
            .encode(Event::BlockStart {
                block: BlockId(1),
                kind: BlockKind::Text,
            })
            .unwrap();
        encoder
            .encode(Event::Text {
                block: BlockId(1),
                text: "x".repeat(200),
                signature: None,
            })
            .unwrap();
        let error = encoder
            .encode(Event::Thinking {
                block: BlockId(2),
                text: "y".repeat(200),
            })
            .unwrap_err();
        assert!(error.to_string().contains("retained too much state"));

        let mut encoder = ResponsesEncoder::new(
            Protocol::OpenAiChat,
            "build",
            "resp_test",
            ToolNameMap::default(),
        );
        encoder.retained = Retained::with_limit(1024);
        encoder.encode(Event::Start).unwrap();
        encoder
            .encode(Event::ToolStart {
                block: BlockId(1),
                index: 0,
                id: "call_a".to_string(),
                name: "alpha".to_string(),
                signature: None,
            })
            .unwrap();
        encoder
            .encode(Event::ToolArgs {
                block: BlockId(1),
                index: 0,
                text: "a".repeat(400),
            })
            .unwrap();
        encoder
            .encode(Event::ToolStart {
                block: BlockId(2),
                index: 1,
                id: "call_b".to_string(),
                name: "beta".to_string(),
                signature: None,
            })
            .unwrap();
        let error = encoder
            .encode(Event::ToolArgs {
                block: BlockId(2),
                index: 1,
                text: "b".repeat(400),
            })
            .unwrap_err();
        assert!(error.to_string().contains("retained too much state"));
    }

    #[test]
    fn messages_encoder_retention_bounds_tool_metadata_not_streamed_arguments() {
        let mut encoder = MessagesEncoder::new(
            Protocol::OpenAiChat,
            "build",
            "resp_test",
            DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES,
            Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES)),
            ToolNameMap::default(),
        );
        encoder.retained = Retained::with_limit(400);
        encoder.encode(Event::Start).unwrap();
        encoder
            .encode(Event::ToolStart {
                block: BlockId(1),
                index: 0,
                id: "a".repeat(150),
                name: "alpha".to_string(),
                signature: None,
            })
            .unwrap();
        // Streamed arguments are not retained state and do not consume the
        // item-state budget.
        for _ in 0..8 {
            encoder
                .encode(Event::ToolArgs {
                    block: BlockId(1),
                    index: 0,
                    text: "a".repeat(100),
                })
                .unwrap();
        }
        let error = encoder
            .encode(Event::ToolStart {
                block: BlockId(2),
                index: 1,
                id: "b".repeat(150),
                name: "beta".to_string(),
                signature: None,
            })
            .unwrap_err();
        assert!(error.to_string().contains("retained too much state"));
    }

    #[test]
    fn responses_placeholder_keeps_an_earlier_item_ahead_of_a_later_completed_tool() {
        let wire = [
            response_created(),
            response_message_added("msg_up", 0),
            response_function_added("fc_a", "call_a", "alpha", 1),
            response_args_delta("fc_a", 1, "{}"),
            response_args_done("fc_a", 1, "{}"),
            response_text_delta("msg_up", 0, "late"),
            response_output_item_done(json!({
                "type": "message", "id": "msg_up", "status": "completed",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "late", "annotations": []}],
            })),
            response_output_item_done(function_item("fc_a", "call_a", "alpha", "{}")),
            response_completed(json!([
                {
                    "type": "message", "id": "msg_up", "status": "completed",
                    "role": "assistant",
                    "content": [{"type": "output_text", "text": "late", "annotations": []}],
                },
                function_item("fc_a", "call_a", "alpha", "{}"),
            ])),
        ]
        .join("");
        let (frames, semantic, terminal) =
            translate(Protocol::OpenAiResponses, Protocol::OpenAiResponses, &wire);
        assert!(semantic && terminal);
        let events = translated_events(&frames);
        let added: Vec<(String, usize)> = events
            .iter()
            .filter(|(_, value)| {
                value.get("type").and_then(Value::as_str) == Some("response.output_item.added")
            })
            .map(|(_, value)| {
                (
                    value
                        .pointer("/item/type")
                        .and_then(Value::as_str)
                        .unwrap()
                        .to_string(),
                    value.get("output_index").and_then(Value::as_u64).unwrap() as usize,
                )
            })
            .collect();
        assert_eq!(
            added,
            vec![("message".to_string(), 0), ("function_call".to_string(), 1)],
            "source-start placeholders keep FIFO output indices"
        );
        let text_delta = events
            .iter()
            .find(|(_, value)| {
                value.get("type").and_then(Value::as_str) == Some("response.output_text.delta")
            })
            .map(|(_, value)| value)
            .unwrap();
        assert_eq!(
            text_delta.get("output_index").and_then(Value::as_u64),
            Some(0),
            "the delayed text stays on the earlier placeholder"
        );
        let completed = events
            .iter()
            .find(|(_, value)| {
                value.get("type").and_then(Value::as_str) == Some("response.completed")
            })
            .map(|(_, value)| value)
            .unwrap();
        let kinds: Vec<&str> = completed
            .pointer("/response/output")
            .and_then(Value::as_array)
            .unwrap()
            .iter()
            .map(|item| item.get("type").and_then(Value::as_str).unwrap())
            .collect();
        assert_eq!(kinds, vec!["message", "function_call"]);
    }

    #[test]
    fn responses_placeholder_alone_is_not_semantic() {
        let mut decoder = SseDecoder::new();
        let mut translator = StreamTranslator::new(
            Protocol::OpenAiResponses,
            Protocol::OpenAiResponses,
            "build",
            "r",
        );
        let mut step = StreamStep::default();
        for event in decoder.feed(response_created().as_bytes()) {
            let value: Value = serde_json::from_str(&event.data).unwrap();
            step = translator
                .push(ParsedFrame::Json {
                    event: event.event.as_deref(),
                    value: &value,
                })
                .unwrap();
        }
        assert!(!step.semantic && step.frames.is_empty());
        for event in decoder.feed(response_message_added("msg_up", 0).as_bytes()) {
            let value: Value = serde_json::from_str(&event.data).unwrap();
            step = translator
                .push(ParsedFrame::Json {
                    event: event.event.as_deref(),
                    value: &value,
                })
                .unwrap();
        }
        assert!(!step.frames.is_empty(), "the placeholder frame is emitted");
        assert!(!step.semantic, "an empty placeholder must not commit");
        assert!(!step.terminal);
    }

    #[test]
    fn messages_tool_ids_that_sanitize_to_the_same_wire_id_are_rejected() {
        let mut encoder = MessagesEncoder::new(
            Protocol::OpenAiChat,
            "build",
            "resp_test",
            DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES,
            Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES)),
            ToolNameMap::default(),
        );
        encoder
            .encode(Event::ToolStart {
                block: BlockId(1),
                index: 0,
                id: "call.a".to_string(),
                name: "alpha".to_string(),
                signature: None,
            })
            .unwrap();
        let error = encoder
            .encode(Event::ToolStart {
                block: BlockId(2),
                index: 1,
                id: "call_a".to_string(),
                name: "beta".to_string(),
                signature: None,
            })
            .unwrap_err();
        assert!(error.to_string().contains("colliding tool ids"), "{error}");
    }

    #[test]
    fn messages_arguments_beyond_the_item_state_bound_stream_or_wait_with_typed_budgets() {
        let budget = Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES));
        let cap = 17 * 1024 * 1024;
        let mut encoder = MessagesEncoder::new(
            Protocol::OpenAiChat,
            "build",
            "resp_test",
            cap,
            budget.clone(),
            ToolNameMap::default(),
        );
        encoder.encode(Event::Start).unwrap();
        encoder
            .encode(Event::ToolStart {
                block: BlockId(1),
                index: 0,
                id: "call_head".to_string(),
                name: "head".to_string(),
                signature: None,
            })
            .unwrap();
        encoder
            .encode(Event::ToolStart {
                block: BlockId(2),
                index: 1,
                id: "call_wait".to_string(),
                name: "wait".to_string(),
                signature: None,
            })
            .unwrap();
        let chunk = "x".repeat(1024 * 1024);
        // Already-streamed head arguments exceed MAX_RETAINED_BYTES but are
        // not retained state.
        for _ in 0..17 {
            drop(
                encoder
                    .encode(Event::ToolArgs {
                        block: BlockId(1),
                        index: 0,
                        text: chunk.clone(),
                    })
                    .unwrap(),
            );
        }
        // Waiting arguments exceed the same bound and rely on the configured
        // local window plus the shared in-flight budget instead.
        for _ in 0..17 {
            drop(
                encoder
                    .encode(Event::ToolArgs {
                        block: BlockId(2),
                        index: 1,
                        text: chunk.clone(),
                    })
                    .unwrap(),
            );
        }
        assert!(
            budget.used() > MAX_RETAINED_BYTES,
            "waiting payload above the item-state bound must still be admitted"
        );
        drop(
            encoder
                .encode(Event::BlockEnd { block: BlockId(1) })
                .unwrap(),
        );
        drop(encoder.take_lease());
        loop {
            let step = encoder.drain().unwrap();
            let empty = step.frames.is_empty();
            drop(step);
            drop(encoder.take_lease());
            if empty {
                break;
            }
        }
        drop(
            encoder
                .encode(Event::BlockEnd { block: BlockId(2) })
                .unwrap(),
        );
        drop(encoder.take_lease());
        loop {
            let step = encoder.drain().unwrap();
            let empty = step.frames.is_empty();
            drop(step);
            drop(encoder.take_lease());
            if empty {
                break;
            }
        }
        encoder
            .encode(Event::Finish {
                finish: Finish::Stop,
                stop_sequence: None,
                input_transformations: Vec::new(),
            })
            .unwrap();
        let terminal = encoder.finish().unwrap();
        assert!(terminal.terminal);
        drop(terminal);
        assert_eq!(budget.used(), 0);

        // Above 16 MiB, the configured local and shared caps still report the
        // typed interleaving refusal rather than a generic retained-state
        // error.
        for (local_cap, global_cap) in [
            (MAX_RETAINED_BYTES, MAX_IN_FLIGHT_WAITING_BYTES),
            (MAX_IN_FLIGHT_WAITING_BYTES, MAX_RETAINED_BYTES),
        ] {
            let budget = Arc::new(InFlightByteBudget::new(global_cap));
            let mut encoder = MessagesEncoder::new(
                Protocol::OpenAiChat,
                "build",
                "resp_test",
                local_cap,
                budget.clone(),
                ToolNameMap::default(),
            );
            encoder.encode(Event::Start).unwrap();
            encoder
                .encode(Event::ToolStart {
                    block: BlockId(1),
                    index: 0,
                    id: "call_head".to_string(),
                    name: "head".to_string(),
                    signature: None,
                })
                .unwrap();
            encoder
                .encode(Event::ToolStart {
                    block: BlockId(2),
                    index: 1,
                    id: "call_wait".to_string(),
                    name: "wait".to_string(),
                    signature: None,
                })
                .unwrap();
            let over = "x".repeat(MAX_RETAINED_BYTES + 1);
            let error = encoder
                .encode(Event::ToolArgs {
                    block: BlockId(2),
                    index: 1,
                    text: over,
                })
                .unwrap_err();
            assert!(
                error.is_interleave_buffer_overflow(),
                "a >16 MiB waiting args refusal must stay typed: {error}"
            );
            drop(encoder);
            assert_eq!(budget.used(), 0);
        }
    }

    #[test]
    fn terminal_snapshot_tool_fallbacks_are_pulled_in_order_for_chat() {
        let mut translator = StreamTranslator::new(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            "build",
            "resp_test",
        );
        push_wire(&mut translator, &response_created()).unwrap();
        let output: Vec<_> = (0..80)
            .map(|i| function_item(&format!("fc_{i}"), &format!("call_{i}"), "f", "{}"))
            .collect();
        let wire = response_completed(json!(output));
        let mut decoder = SseDecoder::new();
        let event = decoder.feed(wire.as_bytes()).pop().unwrap();
        let value = serde_json::from_str(&event.data).unwrap();
        let mut step = translator
            .push(ParsedFrame::Json {
                event: event.event.as_deref(),
                value: &value,
            })
            .unwrap();
        let mut frames = Vec::new();
        loop {
            assert!(
                step.frames.len() <= 5,
                "one pull must not format all fallback calls"
            );
            frames.extend(step.frames);
            if step.terminal {
                break;
            }
            step = translator.drain().unwrap().expect("terminal still pending");
        }
        assert!(translator.drain().unwrap().is_none());
        let output = view(Protocol::OpenAiChat, &frames);
        assert_eq!(output.tools.len(), 80);
        for (index, (id, name, args)) in output.tools.iter().enumerate() {
            assert_eq!(id, &format!("call_{index}"));
            assert_eq!(name, "f");
            assert_eq!(args, "{}");
        }
        assert!(output.terminal);
    }

    #[test]
    fn responses_terminal_pulls_tool_closes_before_the_final_snapshot() {
        let mut translator = StreamTranslator::new(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            "build",
            "resp_test",
        );
        let args = "\0".repeat(40 * 1024);
        for i in 0..24 {
            push_wire(
                &mut translator,
                &chat_tool_call(i, &format!("call_{i}"), "f", &args),
            )
            .unwrap();
        }
        push_wire(&mut translator, &chat_finish("tool_calls")).unwrap();
        let mut step = translator.push(ParsedFrame::Done).unwrap();
        let mut done_items = 0;
        let mut decoder = SseDecoder::new();
        loop {
            if step.terminal {
                assert_eq!(done_items, 24);
                assert_eq!(step.frames.len(), 1, "snapshot has its own pull");
                assert!(step.frames[0].starts_with(b"event: response.completed\n"));
                break;
            }
            assert_eq!(step.frames.len(), 1, "only one close frame per pull");
            assert!(step.frames[0].len() < 250 * 1024);
            for frame in &step.frames {
                for event in decoder.feed(frame) {
                    if event.event.as_deref() == Some("response.output_item.done") {
                        let value: Value = serde_json::from_str(&event.data).unwrap();
                        assert_eq!(value["output_index"], done_items);
                        assert_eq!(value["item"]["arguments"], args);
                        done_items += 1;
                    }
                }
            }
            step = translator.drain().unwrap().expect("terminal still pending");
        }
        assert!(translator.drain().unwrap().is_none());
    }

    #[test]
    fn responses_typed_terminal_pulls_all_open_message_closes_in_order() {
        let mut translator = StreamTranslator::new(
            Protocol::OpenAiResponses,
            Protocol::OpenAiResponses,
            "build",
            "resp_test",
        );
        push_wire(&mut translator, &response_created()).unwrap();
        for i in 0..20 {
            let id = format!("up_{i}");
            push_wire(&mut translator, &response_message_added(&id, i)).unwrap();
            push_wire(
                &mut translator,
                &response_text_delta(&id, i, &format!("text {i}")),
            )
            .unwrap();
        }
        let value = json!({"type": "response.completed", "response": {"status": "completed", "output": []}});
        let mut step = translator
            .push(ParsedFrame::Json {
                event: Some("response.completed"),
                value: &value,
            })
            .unwrap();
        let mut frames = Vec::new();
        while !step.terminal {
            assert_eq!(step.frames.len(), 1);
            frames.extend(step.frames);
            step = translator.drain().unwrap().expect("terminal still pending");
        }
        assert_eq!(step.frames.len(), 1);
        let closes = translated_events(&frames);
        assert_eq!(closes.len(), 60);
        // The text and part closes follow their output slot immediately. The
        // done records are withheld until the terminal snapshot (Go's end()),
        // then released in output-slot order just before the terminal.
        for (index, group) in closes[..40].chunks_exact(2).enumerate() {
            for ((name, value), expected) in group
                .iter()
                .zip(["response.output_text.done", "response.content_part.done"])
            {
                assert_eq!(name.as_deref(), Some(expected));
                assert_eq!(value["output_index"], index);
            }
            assert_eq!(group[0].1["text"], format!("text {index}"));
        }
        for (index, (name, value)) in closes[40..].iter().enumerate() {
            assert_eq!(name.as_deref(), Some("response.output_item.done"));
            assert_eq!(value["output_index"], index);
            assert_eq!(value["item"]["content"][0]["text"], format!("text {index}"));
        }
        assert!(translator.drain().unwrap().is_none());
    }

    #[test]
    fn promoted_backlog_stays_reserved_and_drains_in_bounded_steps() {
        let budget = Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES));
        let mut translator = StreamTranslator::with_limits(
            Protocol::OpenAiResponses,
            Protocol::AnthropicMessages,
            "build",
            "resp_test",
            4 * 1024 * 1024,
            budget.clone(),
        );
        let mut decoder = SseDecoder::new();
        let mut push = |translator: &mut StreamTranslator, wire: &str| {
            let mut last = StreamStep::default();
            for event in decoder.feed(wire.as_bytes()) {
                let value: Value = serde_json::from_str(&event.data).unwrap();
                last = translator
                    .push(ParsedFrame::Json {
                        event: event.event.as_deref(),
                        value: &value,
                    })
                    .unwrap();
            }
            last
        };
        push(&mut translator, &response_created());
        push(
            &mut translator,
            &response_function_added("fc_a", "call_a", "alpha", 0),
        );
        push(
            &mut translator,
            &response_function_added("fc_b", "call_b", "beta", 1),
        );
        push(&mut translator, &response_args_delta("fc_a", 0, "{}"));
        let fragment = "b".repeat(2000);
        let mut b_args = String::new();
        for _ in 0..100 {
            push(&mut translator, &response_args_delta("fc_b", 1, &fragment));
            b_args.push_str(&fragment);
        }
        let waiting_used = budget.used();
        assert!(waiting_used > 0);

        // Ending A promotes B. The step must be bounded, and B's remaining
        // payload must stay reserved until it is emitted.
        let step = push(&mut translator, &response_args_done("fc_a", 0, "{}"));
        assert!(!step.terminal);
        assert!(
            step.frames.len() <= 2,
            "one source frame emitted too much promoted payload: {}",
            step.frames.len()
        );
        assert!(
            budget.used() > 0,
            "the unsent promoted backlog remains charged while the step is held"
        );
        drop(step);
        let delta = loop {
            let step = translator.drain().unwrap().unwrap();
            if step.frames[0].starts_with(b"event: content_block_delta\n") {
                break step;
            }
        };
        let with_delta = budget.used();
        drop(delta);
        let after_handoff = budget.used();
        assert!(
            after_handoff > 0 && after_handoff < with_delta && with_delta <= waiting_used,
            "only the emitted slice is released; the backlog remains reserved"
        );
        let mut drained = 0;
        while let Some(step) = translator.drain().unwrap() {
            assert!(step.frames.len() <= 2);
            drained += 1;
            drop(step);
        }
        assert!(drained > 0, "the remaining backlog was drained");
        let Encoder::Messages(encoder) = &translator.encoder else {
            unreachable!()
        };
        assert_eq!(
            encoder
                .blocks
                .get(encoder.queue.front().unwrap())
                .unwrap()
                .segments
                .capacity(),
            0,
            "an open promoted block must not retain an empty fragment allocation"
        );
        assert!(
            budget.used() > 0,
            "B's block metadata remains until it ends"
        );

        push(&mut translator, &response_args_done("fc_b", 1, &b_args));
        while translator.drain().unwrap().is_some() {}
        push(
            &mut translator,
            &response_completed(json!([
                function_item("fc_a", "call_a", "alpha", "{}"),
                function_item("fc_b", "call_b", "beta", &b_args),
            ])),
        );
        while translator.drain().unwrap().is_some() {}
        assert_eq!(budget.used(), 0, "terminal drops the last reservation");
    }

    #[test]
    fn error_before_semantic_output_does_not_commit_and_truncation_has_no_terminal() {
        let upstream_error = concat!(
            "event: message_start\n",
            "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_err\",\"model\":\"up\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n",
            "event: error\n",
            "data: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"conformance-private\"}}\n\n"
        );
        assert!(run(
            Protocol::AnthropicMessages,
            Protocol::OpenAiChat,
            upstream_error
        )
        .is_err());

        let truncated = concat!(
            "event: message_start\n",
            "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_trunc\",\"model\":\"up\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n",
            "event: content_block_start\n",
            "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
            "event: content_block_delta\n",
            "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"
        );
        let (frames, semantic, terminal) =
            translate(Protocol::AnthropicMessages, Protocol::OpenAiChat, truncated);
        assert!(semantic, "partial text is committed");
        assert!(!terminal, "EOF before message_stop is not a terminal");
        assert!(
            !frames
                .iter()
                .any(|frame| frame.windows(6).any(|w| w == b"[DONE]")),
            "truncation must not invent [DONE]"
        );
        let error =
            stream_error_frame(Protocol::OpenAiChat, "stream_truncated", "stream truncated");
        let mut combined = frames;
        combined.push(error);
        let events = translated_events(&combined);
        assert_eq!(
            events
                .iter()
                .filter_map(|(_, value)| value
                    .get("error")
                    .and_then(|error| error.get("code"))
                    .and_then(Value::as_str))
                .next(),
            Some("stream_truncated")
        );
    }

    #[test]
    fn named_event_mismatch_repeated_or_missing_finish_and_unknown_events() {
        let mismatch = concat!(
            "event: response.completed\n",
            "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"up\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
        );
        assert!(run(Protocol::OpenAiResponses, Protocol::OpenAiChat, mismatch).is_err());

        // An unknown event type is an extension-only frame: it is skipped, not
        // converted into content or a completion.
        let unknown = concat!(
            "event: response.created\n",
            "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"up\",\"status\":\"in_progress\",\"output\":[]}}\n\n",
            "event: response.magic\n",
            "data: {\"type\":\"response.magic\"}\n\n"
        );
        let (frames, semantic, terminal) =
            run(Protocol::OpenAiResponses, Protocol::OpenAiChat, unknown)
                .expect("an extension-only event is skipped");
        assert!(!semantic, "the extension frame is not semantic");
        assert!(!terminal, "the extension frame is not a completion");
        let output = String::from_utf8_lossy(&frames.concat()).into_owned();
        assert!(
            !output.contains("\"finish_reason\":\""),
            "no completion was invented: {output}"
        );

        let duplicate_finish = concat!(
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
            "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
            "data: [DONE]\n\n"
        );
        assert!(run(
            Protocol::OpenAiChat,
            Protocol::AnthropicMessages,
            duplicate_finish
        )
        .is_err());

        let missing_finish = concat!(
            "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"x\"},\"finish_reason\":null}]}\n\n",
            "data: [DONE]\n\n"
        );
        assert!(run(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            missing_finish
        )
        .is_err());
    }

    #[test]
    fn ping_and_usage_only_frames_are_not_semantic_until_content_arrives() {
        let wire = concat!(
            "event: message_start\n",
            "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"up\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":2,\"output_tokens\":1}}}\n\n",
            "event: ping\n",
            "data: {\"type\":\"ping\"}\n\n",
            "event: content_block_start\n",
            "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
            "event: content_block_delta\n",
            "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"\"}}\n\n",
            "event: content_block_delta\n",
            "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n",
            "event: content_block_stop\n",
            "data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
            "event: message_delta\n",
            "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n",
            "event: message_stop\n",
            "data: {\"type\":\"message_stop\"}\n\n"
        );
        // A pre-content 502 case is covered above; here the first semantic step
        // is the actual text delta, not message_start or ping.
        let (frames, semantic, terminal) =
            translate(Protocol::AnthropicMessages, Protocol::OpenAiChat, wire);
        assert!(semantic);
        assert!(terminal);
        let v = view(Protocol::OpenAiChat, &frames);
        assert_eq!(v.text, "x");
        assert_eq!(v.finish, "stop");
    }

    fn protocol_from_id(id: &str) -> Protocol {
        match id {
            "openai-chat" => Protocol::OpenAiChat,
            "openai-responses" => Protocol::OpenAiResponses,
            "anthropic-messages" => Protocol::AnthropicMessages,
            other => panic!("unknown fixture protocol {other}"),
        }
    }

    fn fixture(id: &str) -> Value {
        let raw = match id {
            "response-cross-up-openai-chat-to-anthropic-messages-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-cross-up-openai-chat-to-anthropic-messages-text-stream.json"
            ),
            "response-cross-up-anthropic-messages-to-openai-chat-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-cross-up-anthropic-messages-to-openai-chat-text-stream.json"
            ),
            "response-cross-up-openai-responses-to-openai-chat-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-cross-up-openai-responses-to-openai-chat-text-stream.json"
            ),
            "response-cross-up-openai-chat-to-openai-responses-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-cross-up-openai-chat-to-openai-responses-text-stream.json"
            ),
            "response-cross-up-gemini-to-openai-chat-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-cross-up-gemini-to-openai-chat-text-stream.json"
            ),
            "response-cross-up-ollama-to-openai-chat-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-cross-up-ollama-to-openai-chat-text-stream.json"
            ),
            "response-same-gemini-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-same-gemini-text-stream.json"
            ),
            "response-same-ollama-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-same-ollama-text-stream.json"
            ),
            "response-same-gemini-tools-stream" => include_str!(
                "../../../testdata/conformance/response/response-same-gemini-tools-stream.json"
            ),
            "response-same-anthropic-messages-text-stream" => include_str!(
                "../../../testdata/conformance/response/response-same-anthropic-messages-text-stream.json"
            ),
            "response-same-anthropic-messages-tools-stream" => include_str!(
                "../../../testdata/conformance/response/response-same-anthropic-messages-tools-stream.json"
            ),
            other => panic!("unknown fixture {other}"),
        };
        serde_json::from_str(raw).unwrap()
    }

    fn fixture_usage(protocol: Protocol, usage: &Value, key: &str) -> Option<i64> {
        let path: &[&str] = match (protocol, key) {
            (Protocol::OpenAiChat, "input") => &["prompt_tokens"],
            (Protocol::OpenAiChat, "output") => &["completion_tokens"],
            (Protocol::OpenAiChat, "total") => &["total_tokens"],
            (Protocol::OpenAiChat, "cached") => &["prompt_tokens_details", "cached_tokens"],
            (Protocol::OpenAiChat, "reasoning") => {
                &["completion_tokens_details", "reasoning_tokens"]
            }
            (Protocol::OpenAiResponses, "input") => &["input_tokens"],
            (Protocol::OpenAiResponses, "output") => &["output_tokens"],
            (Protocol::OpenAiResponses, "total") => &["total_tokens"],
            (Protocol::OpenAiResponses, "cached") => &["input_tokens_details", "cached_tokens"],
            (Protocol::OpenAiResponses, "reasoning") => {
                &["output_tokens_details", "reasoning_tokens"]
            }
            (Protocol::AnthropicMessages, "input") => &["input_tokens"],
            (Protocol::AnthropicMessages, "output") => &["output_tokens"],
            (Protocol::AnthropicMessages, "cached") => &["cache_read_input_tokens"],
            (Protocol::AnthropicMessages, "cache_write") => &["cache_creation_input_tokens"],
            _ => &[],
        };
        let mut value = usage;
        for part in path {
            value = value.get(*part)?;
        }
        value.as_i64()
    }

    fn translate_partitioned(
        from: Protocol,
        to: Protocol,
        wire: &str,
        chunk_size: usize,
    ) -> (Vec<Vec<u8>>, bool, bool) {
        let mut translator = StreamTranslator::new(from, to, "wire-large", "conformance");
        let mut frames = Vec::new();
        let mut semantic = false;
        let mut terminal = false;
        let mut push = |frame: ParsedFrame<'_>| -> Result<(), AdapterError> {
            let step = translator.push(frame)?;
            semantic |= step.semantic;
            terminal |= step.terminal;
            frames.extend(step.frames);
            while let Some(step) = translator.drain()? {
                semantic |= step.semantic;
                terminal |= step.terminal;
                frames.extend(step.frames);
            }
            Ok(())
        };
        if from == Protocol::Ollama {
            let mut decoder = crate::ndjson::NdjsonDecoder::new();
            let mut items = Vec::new();
            for chunk in wire.as_bytes().chunks(chunk_size) {
                items.extend(decoder.feed(chunk));
            }
            items.extend(decoder.finish());
            for item in items {
                let crate::ndjson::NdjsonItem::Line(line) = item else {
                    panic!("fixture line exceeded the bound");
                };
                let value: Value = serde_json::from_str(&line).expect("fixture line JSON");
                push(ParsedFrame::Json {
                    event: None,
                    value: &value,
                })
                .expect("ollama translation");
            }
        } else {
            let mut decoder = crate::sse::SseDecoder::new();
            let mut items = Vec::new();
            for chunk in wire.as_bytes().chunks(chunk_size) {
                items.extend(decoder.feed_ordered(chunk));
            }
            items.extend(decoder.finish_framed_ordered());
            for item in items {
                match item {
                    crate::sse::SseItem::Truncated => panic!("fixture frame exceeded the bound"),
                    crate::sse::SseItem::LeadingBom => panic!("fixture starts with a BOM"),
                    crate::sse::SseItem::Event(event) => {
                        let data = event.data.trim();
                        if data == "[DONE]" {
                            push(ParsedFrame::Done).expect("done translation");
                        } else {
                            let value: Value = serde_json::from_str(data).expect("frame JSON");
                            push(ParsedFrame::Json {
                                event: event.event.as_deref(),
                                value: &value,
                            })
                            .expect("sse translation");
                        }
                    }
                }
            }
            // Gemini has no typed end marker: its genuine terminal is the
            // clean framed EOF after the finish reason.
            if from == Protocol::Gemini {
                assert!(!decoder.has_unframed_tail());
                push(ParsedFrame::CleanEof).expect("gemini clean EOF translation");
            }
        }
        (frames, semantic, terminal)
    }

    fn gemini_stream_parts(parts: Value) -> String {
        format!(
            "data: {}\n\ndata: {}\n\n",
            json!({"candidates":[{"index":0,"content":{"role":"model","parts":parts}}]}),
            json!({"candidates":[{"index":0,"content":{"role":"model","parts":[]},"finishReason":"STOP"}]})
        )
    }

    #[test]
    fn gemini_stream_signatures_stay_on_their_visible_or_tool_part() {
        let wire = gemini_stream_parts(json!([
            {"text": "visible", "thoughtSignature": "TEXT_SIG"},
            {
                "functionCall": {"id": "call_1", "name": "echo", "args": {"text": "hi"}},
                "thoughtSignature": "CALL_SIG"
            },
            {"text": "hidden", "thought": true, "thoughtSignature": "THINK_SIG"},
        ]));
        let (frames, semantic, terminal) =
            translate_partitioned(Protocol::Gemini, Protocol::Gemini, &wire, wire.len());
        assert!(semantic && terminal);
        let parts = translated_events(&frames)
            .into_iter()
            .flat_map(|(_, value)| {
                value
                    .pointer("/candidates/0/content/parts")
                    .and_then(Value::as_array)
                    .cloned()
                    .unwrap_or_default()
            })
            .collect::<Vec<Value>>();
        assert!(
            parts.iter().any(|part| {
                part["text"] == "visible"
                    && part.get("thought").is_none()
                    && part["thoughtSignature"] == "TEXT_SIG"
            }),
            "{parts:?}"
        );
        assert!(
            parts.iter().any(|part| {
                part.pointer("/functionCall/name") == Some(&json!("echo"))
                    && part["thoughtSignature"] == "CALL_SIG"
            }),
            "{parts:?}"
        );
        assert!(
            parts.iter().any(|part| {
                part["text"] == "hidden"
                    && part["thought"] == true
                    && (part["thoughtSignature"] == "THINK_SIG"
                        || parts.iter().any(|carrier| {
                            carrier["text"] == "" && carrier["thoughtSignature"] == "THINK_SIG"
                        }))
            }),
            "{parts:?}"
        );

        let text_only =
            gemini_stream_parts(json!([{"text": "visible", "thoughtSignature": "TEXT_SIG"}]));
        let error = run(Protocol::Gemini, Protocol::OpenAiChat, &text_only)
            .expect_err("a text signature cannot cross protocols");
        assert!(
            error.to_string().contains("signature") && error.to_string().contains("text"),
            "{error}"
        );

        let tool_only = gemini_stream_parts(json!([{
            "functionCall": {"id": "call_1", "name": "echo", "args": {}},
            "thoughtSignature": "CALL_SIG",
        }]));
        let error = run(Protocol::Gemini, Protocol::OpenAiChat, &tool_only)
            .expect_err("a tool signature cannot cross protocols");
        assert!(
            error.to_string().contains("signature") && error.to_string().contains("tool"),
            "{error}"
        );
    }

    #[test]
    fn gemini_waits_for_a_final_usage_only_frame_before_its_terminal() {
        let mut translator =
            StreamTranslator::new(Protocol::Gemini, Protocol::OpenAiChat, "build", "resp_test");
        let mut frames = Vec::new();
        let mut semantic = false;
        let mut terminal = false;
        let mut push =
            |value: Value, frames: &mut Vec<Vec<u8>>, semantic: &mut bool, terminal: &mut bool| {
                let step = translator
                    .push(ParsedFrame::Json {
                        event: None,
                        value: &value,
                    })
                    .expect("a legal Gemini frame");
                *semantic |= step.semantic;
                *terminal |= step.terminal;
                frames.extend(step.frames);
                drain_steps(&mut translator, frames, semantic, terminal).expect("drain");
            };
        push(
            json!({"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hi"}]}}]}),
            &mut frames,
            &mut semantic,
            &mut terminal,
        );
        push(
            json!({
                "candidates":[{"index":0,"content":{"role":"model","parts":[]},"finishReason":"STOP"}],
                "usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}
            }),
            &mut frames,
            &mut semantic,
            &mut terminal,
        );
        assert!(
            !terminal,
            "finishReason alone is not the framed end of the stream"
        );
        push(
            json!({"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":7,"thoughtsTokenCount":0}}),
            &mut frames,
            &mut semantic,
            &mut terminal,
        );
        assert!(
            !terminal,
            "a usage-only observation must not fake the terminal"
        );
        let step = translator
            .push(ParsedFrame::CleanEof)
            .expect("clean EOF terminates");
        semantic |= step.semantic;
        terminal |= step.terminal;
        frames.extend(step.frames);
        drain_steps(&mut translator, &mut frames, &mut semantic, &mut terminal).expect("drain");
        assert!(semantic && terminal);
        let view = view(Protocol::OpenAiChat, &frames);
        assert_eq!(view.text, "hi");
        assert_eq!(view.finish, "stop");
        let usage = view.usage.expect("final usage is reported");
        assert_eq!(usage["prompt_tokens"], 11);
        assert_eq!(usage["completion_tokens"], 7);
    }

    #[test]
    fn gemini_prompt_block_reaches_a_content_filter_terminal_at_clean_eof() {
        let mut translator =
            StreamTranslator::new(Protocol::Gemini, Protocol::OpenAiChat, "build", "resp_test");
        let blocked = json!({"promptFeedback":{"blockReason":"SAFETY"}});
        let step = translator
            .push(ParsedFrame::Json {
                event: None,
                value: &blocked,
            })
            .expect("a prompt block is a legal frame");
        assert!(!step.terminal);
        let mut frames = step.frames.into_vec();
        drain_steps(&mut translator, &mut frames, &mut false, &mut false)
            .expect("drain the start prefix");
        let step = translator
            .push(ParsedFrame::CleanEof)
            .expect("clean EOF terminates");
        assert!(step.terminal);
        frames.extend(step.frames);
        drain_steps(&mut translator, &mut frames, &mut false, &mut false).expect("drain");
        let view = view(Protocol::OpenAiChat, &frames);
        assert_eq!(view.finish, "content_filter");
        assert!(view.text.is_empty());
    }

    #[test]
    fn gemini_without_a_finish_reason_or_block_is_not_a_success_terminal() {
        let mut translator =
            StreamTranslator::new(Protocol::Gemini, Protocol::OpenAiChat, "build", "resp_test");
        let text = json!({"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"truncated"}]}}]});
        translator
            .push(ParsedFrame::Json {
                event: None,
                value: &text,
            })
            .expect("the valid prefix is delivered");
        while translator.drain().expect("drain").is_some() {}
        let error = translator
            .push(ParsedFrame::CleanEof)
            .expect_err("EOF without a finish is not a successful completion");
        assert!(error.to_string().contains("finish reason"), "{error}");
    }

    #[test]
    fn gemini_and_ollama_streams_are_partition_independent() {
        for (id, from) in [
            (
                "response-cross-up-gemini-to-openai-chat-text-stream",
                Protocol::Gemini,
            ),
            (
                "response-cross-up-ollama-to-openai-chat-text-stream",
                Protocol::Ollama,
            ),
        ] {
            let case = fixture(id);
            let wire = case["upstream_body"].as_str().unwrap();
            let (whole, semantic, terminal) =
                translate_partitioned(from, Protocol::OpenAiChat, wire, wire.len());
            assert!(semantic && terminal, "{id}");
            let expected = view(Protocol::OpenAiChat, &whole);
            assert_eq!(expected.text, "matrix text Ω", "{id}");
            for size in [1, 2, 3, 7, 64] {
                let (frames, semantic, terminal) =
                    translate_partitioned(from, Protocol::OpenAiChat, wire, size);
                assert!(semantic && terminal, "{id}: chunk {size}");
                let actual = view(Protocol::OpenAiChat, &frames);
                assert_eq!(actual.text, expected.text, "{id}: chunk {size}");
                assert_eq!(actual.finish, expected.finish, "{id}: chunk {size}");
                assert_eq!(actual.tools, expected.tools, "{id}: chunk {size}");
            }
        }
    }

    fn combined_tool_wire(payload: usize) -> String {
        let arguments = serde_json::to_string(&json!({"text": "x".repeat(payload)}))
            .expect("arguments are JSON");
        let mut wire = chat_role();
        let chunks: Vec<&str> = arguments
            .as_bytes()
            .chunks(64 * 1024)
            .map(|chunk| std::str::from_utf8(chunk).expect("ASCII argument chunks"))
            .collect();
        wire.push_str(&chat_tool_call(0, "call_1", "echo", chunks[0]));
        for chunk in &chunks[1..] {
            wire.push_str(&chat_tool_call(0, "", "", chunk));
        }
        wire.push_str(&chat_finish("tool_calls"));
        wire.push_str("data: [DONE]\n\n");
        wire
    }

    #[test]
    fn gemini_and_ollama_target_frames_fit_their_reader_bounds() {
        for target in [Protocol::Gemini, Protocol::Ollama] {
            let (frames, semantic, terminal) = run(
                Protocol::OpenAiChat,
                target,
                // Small enough for one encoded tool frame.
                &combined_tool_wire(8 * 1024),
            )
            .expect("a bounded tool call converts");
            assert!(semantic && terminal, "{target:?}");
            assert!(!frames.is_empty(), "{target:?}");
        }

        // Gemini's SSE frames share the adopted 16 MiB image/stream bound, so
        // a 300 KiB combined tool call now fits instead of tripping the old
        // 256 KiB line cap.
        let (frames, semantic, terminal) = run(
            Protocol::OpenAiChat,
            Protocol::Gemini,
            &combined_tool_wire(300 * 1024),
        )
        .expect("the adopted 16 MiB SSE bound carries a combined tool call");
        assert!(semantic && terminal);
        assert!(!frames.is_empty());

        // Ollama's NDJSON reader keeps the independent 256 KiB line bound.
        let error = run(
            Protocol::OpenAiChat,
            Protocol::Ollama,
            // Many valid argument deltas combine into one oversized target frame.
            &combined_tool_wire(300 * 1024),
        )
        .expect_err("an over-cap Ollama target frame must fail before emission");
        assert!(
            error.to_string().contains("bound") || error.to_string().contains("frame"),
            "{error}"
        );
    }

    #[test]
    fn gemini_and_ollama_text_runs_keep_one_target_block_and_item() {
        for (id, from) in [
            ("response-same-gemini-text-stream", Protocol::Gemini),
            ("response-same-ollama-text-stream", Protocol::Ollama),
        ] {
            let case = fixture(id);
            let wire = case["upstream_body"].as_str().unwrap();

            let (frames, semantic, terminal) =
                translate_partitioned(from, Protocol::AnthropicMessages, wire, wire.len());
            assert!(semantic && terminal, "{id}");
            assert_eq!(
                messages_trace(&translated_events(&frames)),
                vec![
                    "start:0:text:",
                    "delta:0:text_delta:matrix ",
                    "delta:0:text_delta:text ",
                    "delta:0:text_delta:Ω",
                    "stop:0",
                ],
                "{id}: one text block for the whole run"
            );

            let (frames, semantic, terminal) =
                translate_partitioned(from, Protocol::OpenAiResponses, wire, wire.len());
            assert!(semantic && terminal, "{id}");
            let events = translated_events(&frames);
            let count = |kind: &str| {
                events
                    .iter()
                    .filter(|(_, value)| value.get("type").and_then(Value::as_str) == Some(kind))
                    .count()
            };
            let message_items = events
                .iter()
                .filter(|(_, value)| {
                    value.get("type").and_then(Value::as_str) == Some("response.output_item.added")
                        && value.pointer("/item/type").and_then(Value::as_str) == Some("message")
                })
                .count();
            assert_eq!(message_items, 1, "{id}: one message item for the whole run");
            assert_eq!(
                count("response.output_text.delta"),
                3,
                "{id}: every source text chunk stays a delta"
            );
            assert_eq!(
                count("response.output_item.done"),
                1,
                "{id}: the message closes once"
            );
        }
    }

    #[test]
    fn same_wire_gemini_tool_parts_keep_separate_output_frames() {
        let case = fixture("response-same-gemini-tools-stream");
        let wire = case["upstream_body"].as_str().unwrap();
        let (frames, semantic, terminal) =
            translate_partitioned(Protocol::Gemini, Protocol::Gemini, wire, wire.len());
        assert!(semantic && terminal);
        assert_eq!(frames.len(), 3, "two call parts and one finish frame");

        let body = |frame: &[u8]| -> Value {
            let text = std::str::from_utf8(frame).expect("SSE frame is UTF-8");
            let data = text
                .strip_prefix("data: ")
                .expect("Gemini frame is an unnamed data line")
                .trim_end();
            serde_json::from_str(data).expect("frame JSON")
        };
        let first = body(&frames[0]);
        let first_parts = first
            .pointer("/candidates/0/content/parts")
            .and_then(Value::as_array)
            .expect("first call parts");
        assert_eq!(first_parts.len(), 1);
        assert_eq!(
            first_parts[0].pointer("/functionCall/id"),
            Some(&json!("call_a"))
        );
        assert_eq!(
            first_parts[0].pointer("/functionCall/args/path"),
            Some(&json!("alpha.txt"))
        );
        let second = body(&frames[1]);
        let second_parts = second
            .pointer("/candidates/0/content/parts")
            .and_then(Value::as_array)
            .expect("second call parts");
        assert_eq!(second_parts.len(), 1);
        assert_eq!(
            second_parts[0].pointer("/functionCall/id"),
            Some(&json!("call_b"))
        );
        let final_frame = body(&frames[2]);
        assert_eq!(
            final_frame.pointer("/candidates/0/finishReason"),
            Some(&json!("STOP"))
        );
        assert_eq!(
            final_frame.pointer("/usageMetadata/promptTokenCount"),
            Some(&json!(11))
        );
    }

    #[test]
    fn same_wire_messages_start_usage_stays_empty_until_message_delta() {
        for id in [
            "response-same-anthropic-messages-text-stream",
            "response-same-anthropic-messages-tools-stream",
        ] {
            let case = fixture(id);
            let wire = case["upstream_body"].as_str().unwrap();
            let (frames, semantic, terminal) = translate_partitioned(
                Protocol::AnthropicMessages,
                Protocol::AnthropicMessages,
                wire,
                wire.len(),
            );
            assert!(semantic && terminal, "{id}");
            let events = translated_events(&frames);
            let start = events
                .iter()
                .find(|(_, value)| {
                    value.get("type").and_then(Value::as_str) == Some("message_start")
                })
                .map(|(_, value)| value)
                .expect("message_start");
            assert_eq!(
                start.pointer("/message/usage"),
                Some(&json!({})),
                "{id}: Go leaves final counters until message_delta"
            );
            let delta = events
                .iter()
                .find(|(_, value)| {
                    value.get("type").and_then(Value::as_str) == Some("message_delta")
                })
                .map(|(_, value)| value)
                .expect("message_delta");
            assert_eq!(
                delta.pointer("/usage/input_tokens"),
                Some(&json!(11)),
                "{id}"
            );
            assert_eq!(
                delta.pointer("/usage/output_tokens"),
                Some(&json!(7)),
                "{id}"
            );
        }
    }

    #[test]
    fn pinned_text_stream_fixtures_match_expected_semantics() {
        for id in [
            "response-cross-up-openai-chat-to-anthropic-messages-text-stream",
            "response-cross-up-anthropic-messages-to-openai-chat-text-stream",
            "response-cross-up-openai-responses-to-openai-chat-text-stream",
            "response-cross-up-openai-chat-to-openai-responses-text-stream",
        ] {
            let case = fixture(id);
            let from = protocol_from_id(case["upstream"].as_str().unwrap());
            let to = protocol_from_id(case["client"].as_str().unwrap());
            let wire = case["upstream_body"].as_str().unwrap();
            let expect = &case["expect"]["response"];
            let public_model = case["client_body"]["model"].as_str().unwrap();
            let (frames, semantic, terminal) = translate(from, to, wire);
            assert!(semantic, "{id} did not commit");
            assert!(terminal, "{id} lost its terminal");
            let v = view(to, &frames);
            assert_eq!(v.text, expect["text"].as_str().unwrap(), "{id}");
            assert_eq!(v.model, public_model, "{id}");
            assert_eq!(v.finish, expect["finish_reason"].as_str().unwrap(), "{id}");
            let usage = v.usage.unwrap_or(Value::Null);
            if let Some(expected) = expect.get("usage").and_then(Value::as_object) {
                for (key, value) in expected {
                    let want = value.as_i64().unwrap();
                    assert_eq!(
                        fixture_usage(to, &usage, key),
                        Some(want),
                        "{id}: usage.{key}"
                    );
                }
            }
        }
    }

    fn function_call_items(events: &[(Option<String>, Value)], kind: &str) -> Vec<Value> {
        events
            .iter()
            .filter(|(name, _)| name.as_deref() == Some(kind))
            .flat_map(|(_, value)| {
                if kind == "response.completed" {
                    value["response"]["output"]
                        .as_array()
                        .cloned()
                        .unwrap_or_default()
                } else {
                    vec![value["item"].clone()]
                }
            })
            .filter(|item| item["type"] == "function_call")
            .collect()
    }

    #[test]
    fn responses_target_restores_namespace_on_added_done_and_completed_items() {
        let mut selected = ToolNameMap::default();
        selected.insert(
            "alias_lookup".to_string(),
            "synthetic_namespace".to_string(),
            "lookup".to_string(),
        );
        let wire = [
            chat_role(),
            chat_tool_call(0, "call_a", "alias_lookup", "{\"q\":1}"),
            chat_tool_call(1, "call_b", "plain_call", "{}"),
            chat_finish("tool_calls"),
            "data: [DONE]\n\n".to_string(),
        ]
        .concat();
        let mut translator = StreamTranslator::new_with_tool_names(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            "build",
            "resp_test",
            selected,
        );
        let (frames, semantic, terminal) = push_wire(&mut translator, &wire).unwrap();
        assert!(semantic && terminal);
        let events = translated_events(&frames);

        let added = function_call_items(&events, "response.output_item.added");
        assert_eq!(added.len(), 2);
        assert_eq!(added[0]["name"], "lookup");
        assert_eq!(added[0]["namespace"], "synthetic_namespace");
        assert_eq!(added[1]["name"], "plain_call");
        assert!(added[1].get("namespace").is_none());

        let done = function_call_items(&events, "response.output_item.done");
        assert_eq!(done.len(), 2);
        assert_eq!(done[0]["name"], "lookup");
        assert_eq!(done[0]["namespace"], "synthetic_namespace");
        assert_eq!(done[1]["name"], "plain_call");
        assert!(done[1].get("namespace").is_none());

        let completed = function_call_items(&events, "response.completed");
        assert_eq!(completed.len(), 2);
        assert_eq!(completed[0]["name"], "lookup");
        assert_eq!(completed[0]["namespace"], "synthetic_namespace");
        assert_eq!(completed[1]["name"], "plain_call");
        assert!(completed[1].get("namespace").is_none());
    }

    #[test]
    fn streaming_limits_entry_point_accepts_the_selected_attempt_map() {
        let mut selected = ToolNameMap::default();
        selected.insert(
            "alias_read".to_string(),
            "synthetic_namespace".to_string(),
            "read".to_string(),
        );
        let wire = [
            chat_role(),
            chat_tool_call(0, "call_a", "alias_read", "{}"),
            chat_finish("tool_calls"),
            "data: [DONE]\n\n".to_string(),
        ]
        .concat();
        let mut translator = StreamTranslator::with_limits_and_tool_names(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            "build",
            "resp_test",
            DEFAULT_MESSAGES_MAX_WAITING_TOOL_BYTES,
            Arc::new(InFlightByteBudget::new(MAX_IN_FLIGHT_WAITING_BYTES)),
            selected,
        );
        let (frames, _, terminal) = push_wire(&mut translator, &wire).unwrap();
        assert!(terminal);
        let events = translated_events(&frames);
        let done = function_call_items(&events, "response.output_item.done");
        assert_eq!(done.len(), 1);
        assert_eq!(done[0]["name"], "read");
        assert_eq!(done[0]["namespace"], "synthetic_namespace");
    }

    #[test]
    fn native_responses_namespace_survives_added_done_and_completed() {
        let mut conflicting = ToolNameMap::default();
        conflicting.insert(
            "lookup".to_string(),
            "other_namespace".to_string(),
            "other_name".to_string(),
        );
        let wire = [
            response_created(),
            response_frame(
                "response.output_item.added",
                json!({
                    "type": "response.output_item.added",
                    "output_index": 0,
                    "item": {
                        "type": "function_call", "id": "fc_1", "call_id": "call_a",
                        "name": "lookup", "namespace": "synthetic_namespace",
                        "arguments": "", "status": "in_progress",
                    },
                }),
            ),
            response_args_delta("fc_1", 0, "{\"q\":1}"),
            response_args_done("fc_1", 0, "{\"q\":1}"),
            response_output_item_done(json!({
                "type": "function_call", "id": "fc_1", "call_id": "call_a",
                "name": "lookup", "namespace": "synthetic_namespace",
                "arguments": "{\"q\":1}", "status": "completed",
            })),
            response_completed(json!([json!({
                "type": "function_call", "id": "fc_1", "call_id": "call_a",
                "name": "lookup", "namespace": "synthetic_namespace",
                "arguments": "{\"q\":1}", "status": "completed",
            })])),
        ]
        .concat();
        let mut translator = StreamTranslator::new_with_tool_names(
            Protocol::OpenAiResponses,
            Protocol::OpenAiResponses,
            "build",
            "resp_test",
            conflicting,
        );
        let (frames, semantic, terminal) = push_wire(&mut translator, &wire).unwrap();
        assert!(semantic && terminal);
        let events = translated_events(&frames);
        for kind in [
            "response.output_item.added",
            "response.output_item.done",
            "response.completed",
        ] {
            let items = function_call_items(&events, kind);
            assert_eq!(items.len(), 1, "{kind}");
            assert_eq!(items[0]["name"], "lookup", "{kind}");
            assert_eq!(
                items[0]["namespace"], "synthetic_namespace",
                "the native namespace wins over the attempt map: {kind}"
            );
        }
    }

    #[test]
    fn native_responses_namespace_from_the_final_item_reaches_done_and_completed() {
        let wire = [
            response_created(),
            response_function_added("fc_1", "call_a", "lookup", 0),
            response_args_delta("fc_1", 0, "{}"),
            response_args_done("fc_1", 0, "{}"),
            response_output_item_done(json!({
                "type": "function_call", "id": "fc_1", "call_id": "call_a",
                "name": "lookup", "namespace": "synthetic_namespace",
                "arguments": "{}", "status": "completed",
            })),
            response_completed(json!([json!({
                "type": "function_call", "id": "fc_1", "call_id": "call_a",
                "name": "lookup", "namespace": "synthetic_namespace",
                "arguments": "{}", "status": "completed",
            })])),
        ]
        .concat();
        let mut translator = StreamTranslator::new(
            Protocol::OpenAiResponses,
            Protocol::OpenAiResponses,
            "build",
            "resp_test",
        );
        let (frames, semantic, terminal) = push_wire(&mut translator, &wire).unwrap();
        assert!(semantic && terminal);
        let events = translated_events(&frames);
        let added = function_call_items(&events, "response.output_item.added");
        assert_eq!(added.len(), 1);
        assert!(
            added[0].get("namespace").is_none(),
            "the source had no namespace on the added item"
        );
        let done = function_call_items(&events, "response.output_item.done");
        assert_eq!(done.len(), 1);
        assert_eq!(done[0]["namespace"], "synthetic_namespace");
        let completed = function_call_items(&events, "response.completed");
        assert_eq!(completed.len(), 1);
        assert_eq!(completed[0]["namespace"], "synthetic_namespace");
    }
}

#[cfg(test)]
mod retained_page_tests {
    use super::*;

    #[test]
    fn retained_text_pages_hold_exact_bytes_without_a_page_aligned_prefix() {
        let mut text = RetainedText::default();
        let mut expected = String::new();
        // The inline prefix holds the first 64 bytes, so the first page covers
        // bytes 64..=159. A two-byte codepoint at bytes 159/160 straddles that
        // page boundary; neither half is valid UTF-8 on its own, so only byte
        // concatenation is legal.
        for chunk in ["a".repeat(159), "é".into(), "b".repeat(129)] {
            text.push_str(&chunk);
            expected.push_str(&chunk);
        }
        assert_eq!(
            text.pages.len(),
            3,
            "96-byte pages after the 64-byte inline prefix, including a split codepoint"
        );
        assert!(text.eq_str(&expected));
        assert_eq!(text.into_string(), expected);
    }

    #[test]
    fn retained_text_does_not_grow_a_prefix_when_its_tail_is_full() {
        let mut text = RetainedText::default();
        let payload = "x".repeat(RETAINED_TEXT_PAGE_BYTES);
        for _ in 0..160 {
            text.push_str(&payload);
        }
        // The prefix holds the first 64 bytes. Each later full-size delta
        // fills the current page and opens exactly one fixed node for the
        // remainder; no page grows or copies an earlier page.
        assert_eq!(text.pages.len(), 160);
        for page in text.pages.iter().take(159) {
            assert_eq!(usize::from(page.len), RETAINED_TEXT_PAGE_BYTES);
        }
        assert_eq!(
            usize::from(text.pages.back().expect("last page").len),
            32,
            "the final page holds the tail after 160 x 96 bytes"
        );
        assert_eq!(text.len(), 160 * RETAINED_TEXT_PAGE_BYTES);
        assert!(text.eq_str(&payload.repeat(160)));
    }

    #[test]
    fn retained_text_fills_a_partial_tail_before_opening_another_page() {
        let mut text = RetainedText::default();
        text.push_str(&"a".repeat(64));
        assert_eq!(text.pages.len(), 0, "64 bytes stay in the inline prefix");
        text.push_str(&"b".repeat(20));
        assert_eq!(text.pages.len(), 1);
        assert_eq!(usize::from(text.pages.front().expect("one page").len), 20);
        text.push_str(&"c".repeat(76));
        assert_eq!(text.pages.len(), 1);
        assert_eq!(usize::from(text.pages.front().expect("one page").len), 96);
        text.push_str(&"d".repeat(30));
        assert_eq!(text.pages.len(), 2);
        assert_eq!(
            text.into_string(),
            format!(
                "{}{}{}{}",
                "a".repeat(64),
                "b".repeat(20),
                "c".repeat(76),
                "d".repeat(30)
            )
        );
    }

    #[test]
    fn retained_text_small_prefixes_charge_only_after_the_inline_prefix() {
        let node = retained_page_charge();
        for (length, pages, bytes) in [
            (0usize, 0usize, 0u64),
            (1, 0, 0),
            (64, 0, 0),
            (65, 1, node),
            (160, 1, node),
            (161, 2, 2 * node),
        ] {
            let payload = "x".repeat(length);
            let mut text = RetainedText::default();
            let stats = push_stats(&mut text, &payload);
            assert_eq!(stats.realloc_count, 0, "{length}B append reallocated");
            assert_eq!(
                stats.bytes, bytes,
                "{length}B append charged {} bytes instead of {bytes}",
                stats.bytes
            );
            assert_eq!(text.pages.len(), pages, "{length}B page count");
            assert_eq!(text.len(), length);
            assert!(text.eq_str(&payload));
            assert_eq!(text.into_string(), payload);
        }
    }

    #[test]
    fn retained_text_97_byte_streams_charge_one_page_at_most() {
        let node = retained_page_charge();
        for partition in [vec![97usize], vec![1usize; 97]] {
            let mut text = RetainedText::default();
            let mut allocated = 0u64;
            let mut appended = 0usize;
            for size in partition {
                let chunk = "x".repeat(size);
                let stats = push_stats(&mut text, &chunk);
                assert_eq!(stats.realloc_count, 0, "append reallocated");
                allocated += stats.bytes;
                appended += chunk.len();
            }
            assert_eq!(appended, 97);
            assert_eq!(
                allocated, node,
                "64 inline bytes and 33 in one page must charge one node"
            );
            assert!(
                allocated <= 2 * appended as u64,
                "97 appended bytes charged {allocated} bytes"
            );
            assert_eq!(text.into_string(), "x".repeat(97));
        }
    }

    fn push_stats(text: &mut RetainedText, payload: &str) -> crate::test_alloc::AllocStats {
        let ((), stats) = crate::test_alloc::measure(|| text.push_str(payload));
        stats
    }

    #[test]
    fn retained_text_append_inside_a_page_never_allocates_or_reallocs() {
        let node = retained_page_charge();
        let mut text = RetainedText::default();
        text.push_str(&"a".repeat(65));
        assert_eq!(text.pages.len(), 1);
        let fill = push_stats(&mut text, &"b".repeat(95));
        assert_eq!(fill.count, 0, "a fitting append must not allocate");
        assert_eq!(fill.realloc_count, 0, "a fitting append must not realloc");
        assert_eq!(text.pages.len(), 1);
        let spill = push_stats(&mut text, "c");
        assert_eq!(spill.bytes, node, "the next byte opens one page");
        assert_eq!(spill.alloc_count, 1);
        assert_eq!(spill.realloc_count, 0);
        assert_eq!(text.pages.len(), 2);
        assert_eq!(
            text.into_string(),
            format!("{}{}{}", "a".repeat(65), "b".repeat(95), "c")
        );
    }

    #[test]
    fn retained_text_spill_keeps_the_prefix_and_older_pages_in_place() {
        let node = retained_page_charge();
        let mut text = RetainedText::default();
        let prefix = "p".repeat(64);
        text.push_str(&prefix);
        assert_eq!(text.pages.len(), 0);
        let prefix_address = text.prefix.as_ptr();
        let prefix_bytes = text.prefix;

        let spill = push_stats(&mut text, "q");
        assert_eq!(spill.bytes, node, "spill opens exactly one page");
        assert_eq!(spill.alloc_count, 1);
        assert_eq!(spill.realloc_count, 0);
        assert_eq!(
            text.prefix.as_ptr(),
            prefix_address,
            "the inline prefix must stay in place after spill"
        );
        assert_eq!(text.prefix, prefix_bytes);
        assert_eq!(text.prefix_len, 64);
        assert_eq!(text.pages.len(), 1);
        let page = text.pages.front().expect("one page");
        assert_eq!(
            usize::from(page.len),
            1,
            "the new page holds only the spilled byte, not a copied prefix"
        );
        assert_eq!(&page.bytes[..1], b"q");
        text.push_str(&"r".repeat(95));
        let page = text.pages.front().expect("full page");
        assert_eq!(usize::from(page.len), 96);
        let page_address = page as *const RetainedTextPage;
        let page_bytes = page.bytes;

        text.push_str(&"s".repeat(200));
        let older = text.pages.front().expect("older page");
        assert_eq!(
            older as *const RetainedTextPage, page_address,
            "an older page must not move"
        );
        assert_eq!(older.bytes, page_bytes, "an older page must not change");
        assert_eq!(usize::from(older.len), RETAINED_TEXT_PAGE_BYTES);
        assert!(text.eq_str(&format!("{prefix}q{}{}", "r".repeat(95), "s".repeat(200))));
    }

    #[test]
    fn retained_text_varied_utf8_partitions_join_to_the_same_text() {
        let payload = format!(
            "{}é{}β{}γtail-☃",
            "a".repeat(63),
            "b".repeat(94),
            "c".repeat(94)
        );
        // The first codepoint straddles the 64-byte prefix/page boundary, the
        // next straddles the page 1/2 boundary at 160, and the last straddles
        // page 2/3 at 256.
        let mut expected = "a".repeat(63);
        expected.push('é');
        expected.push_str(&"b".repeat(94));
        expected.push('β');
        expected.push_str(&"c".repeat(94));
        expected.push('γ');
        expected.push_str("tail-☃");
        assert_eq!(payload, expected);
        assert!(!payload.is_char_boundary(64));
        assert!(!payload.is_char_boundary(160));
        assert!(!payload.is_char_boundary(256));

        let chars: Vec<char> = payload.chars().collect();
        for step in [1usize, 5, chars.len()] {
            let mut text = RetainedText::default();
            for chunk in chars.chunks(step) {
                let piece: String = chunk.iter().collect();
                text.push_str(&piece);
            }
            assert!(text.eq_str(&payload), "UTF-8 partition step {step}");
            assert_eq!(text.into_string(), payload, "UTF-8 partition step {step}");
        }
    }

    #[test]
    fn frame_batch_keeps_a_single_frame_inline_and_preserves_order() {
        let single = FrameBatch {
            one: Some(b"one".to_vec()),
            many: Vec::new(),
        };
        assert_eq!(single.len(), 1);
        assert_eq!(single.wire_bytes(), 3);
        assert_eq!(
            single.into_iter().collect::<Vec<_>>(),
            vec![b"one".to_vec()]
        );

        let mut batch = FrameBatch::default();
        batch.push(b"a".to_vec());
        batch.push(b"bb".to_vec());
        batch.push(b"ccc".to_vec());
        assert_eq!(batch.len(), 3);
        assert_eq!(&batch[0], b"a");
        assert_eq!(&batch[2], b"ccc");
        assert_eq!(batch.wire_bytes(), 6);
        assert_eq!(
            batch.into_iter().collect::<Vec<_>>(),
            vec![b"a".to_vec(), b"bb".to_vec(), b"ccc".to_vec()]
        );
    }
}

/// Default CI guard for the retained-text and retained-thinking append
/// buffers themselves, not for whole translation.
///
/// Scope: the three emitting cross-protocol text lanes and the emitting
/// thinking lanes. A source path that retains text but emits no downstream
/// bytes has no wire denominator and is not asserted here; its append volume
/// is still bounded by the buffer-level 2x UTF-8 rule. Map startup, output
/// frame construction, and the one-time close flatten are outside the probe.
#[cfg(test)]
mod retained_append_gate_tests {
    use super::*;
    use crate::test_alloc::measure;
    use crate::test_fixture as fixture;

    fn feed_one(
        translator: &mut StreamTranslator,
        frame: &fixture::Frame,
    ) -> Result<(usize, usize), String> {
        let step = match frame {
            fixture::Frame::Json(frame) => translator.push(ParsedFrame::Json {
                event: frame.event,
                value: &frame.value,
            }),
            fixture::Frame::Done => translator.push(ParsedFrame::Done),
            fixture::Frame::CleanEof => translator.push(ParsedFrame::CleanEof),
        }
        .map_err(|error| error.to_string())?;
        let mut frames = 0;
        let mut wire_bytes = 0;
        wire_bytes += step.wire_len();
        frames += step.into_frames().count();
        while let Some(step) = translator.drain().map_err(|error| error.to_string())? {
            wire_bytes += step.wire_len();
            frames += step.into_frames().count();
        }
        Ok((frames, wire_bytes))
    }

    fn feed_frames(
        translator: &mut StreamTranslator,
        frames: &[fixture::Frame],
    ) -> Result<usize, String> {
        let mut wire_bytes = 0;
        for frame in frames {
            wire_bytes += feed_one(translator, frame)?.1;
        }
        Ok(wire_bytes)
    }

    fn text_frame(from: Protocol, text: &str) -> fixture::Frame {
        let (event, value) = match from {
            Protocol::OpenAiChat => (
                None,
                json!({
                    "choices": [{
                        "index": 0,
                        "delta": {"content": text},
                        "finish_reason": null
                    }]
                }),
            ),
            Protocol::OpenAiResponses => (
                Some("response.output_text.delta"),
                json!({
                    "type": "response.output_text.delta",
                    "item_id": "msg_fixture",
                    "output_index": 0,
                    "content_index": 0,
                    "delta": text,
                }),
            ),
            Protocol::AnthropicMessages => (
                Some("content_block_delta"),
                json!({
                    "type": "content_block_delta",
                    "index": 0,
                    "delta": {"type": "text_delta", "text": text}
                }),
            ),
            _ => panic!("the retained-text gate covers Chat, Responses and Messages sources"),
        };
        fixture::Frame::Json(fixture::SourceFrame { event, value })
    }

    fn thinking_frame(from: Protocol, text: &str) -> fixture::Frame {
        let (event, value) = match from {
            Protocol::OpenAiChat => (
                None,
                json!({
                    "choices": [{
                        "index": 0,
                        "delta": {"reasoning_content": text},
                        "finish_reason": null
                    }]
                }),
            ),
            Protocol::OpenAiResponses => (
                Some("response.reasoning_summary_text.delta"),
                json!({
                    "type": "response.reasoning_summary_text.delta",
                    "item_id": "reasoning_fixture",
                    "output_index": 1,
                    "summary_index": 0,
                    "delta": text,
                }),
            ),
            Protocol::AnthropicMessages => (
                Some("content_block_delta"),
                json!({
                    "type": "content_block_delta",
                    "index": 0,
                    "delta": {"type": "thinking_delta", "thinking": text}
                }),
            ),
            _ => panic!("the retained-thinking gate covers Chat, Responses and Messages sources"),
        };
        fixture::Frame::Json(fixture::SourceFrame { event, value })
    }

    /// Drive one emitting source lane and check the retained-append ledger.
    ///
    /// `expected_pages` is the exact number of 96-byte page nodes opened by
    /// each source text event; the inline 64-byte prefix is free. The page
    /// charge is measured from the allocator, not assumed from the payload
    /// size. Emitted bytes are the whole `push + drain` wire sum and are
    /// pinned by the caller so a lane that stops emitting or drops an event
    /// cannot make the ratio pass by shrinking its denominator.
    fn drive_retained_lane(
        from: Protocol,
        to: Protocol,
        lifecycle: &[fixture::Frame],
        frames: &[fixture::Frame],
        expected_lengths: &[usize],
        expected_pages: &[u64],
        expected_emitted: usize,
    ) -> retained_alloc_probe::AppendStats {
        assert_eq!(frames.len(), expected_lengths.len());
        assert_eq!(frames.len(), expected_pages.len());
        let node = retained_page_charge();
        let mut translator = StreamTranslator::new(from, to, fixture::MODEL, "resp_fixture");
        feed_frames(&mut translator, lifecycle).expect("lifecycle converts");
        retained_alloc_probe::reset();
        let mut total_emitted = 0usize;
        for (index, frame) in frames.iter().enumerate() {
            let before = retained_alloc_probe::stats();
            let (result, _) = measure(|| feed_one(&mut translator, frame));
            let after = retained_alloc_probe::stats();
            let delta = after - before;
            let (output_frames, emitted) = result.expect("retained text converts");
            assert!(
                output_frames > 0 && emitted > 0,
                "{}->{} increment {index} emitted no wire bytes",
                from.as_str(),
                to.as_str()
            );
            assert_eq!(
                delta.appends,
                1,
                "{}->{} increment {index} must append exactly once",
                from.as_str(),
                to.as_str()
            );
            assert_eq!(
                delta.appended_bytes,
                expected_lengths[index] as u64,
                "{}->{} increment {index} appended the wrong text volume",
                from.as_str(),
                to.as_str()
            );
            assert_eq!(
                delta.allocations,
                expected_pages[index],
                "{}->{} increment {index} page allocation count",
                from.as_str(),
                to.as_str()
            );
            assert_eq!(
                delta.bytes,
                expected_pages[index] * node,
                "{}->{} increment {index} page allocation bytes",
                from.as_str(),
                to.as_str()
            );
            assert!(
                delta.bytes <= (2 * emitted as u64).max(node),
                "{}->{} increment {index} retained append charged {} bytes for {emitted} emitted \
                 bytes and a {node}-byte node",
                from.as_str(),
                to.as_str(),
                delta.bytes,
            );
            total_emitted += emitted;
        }
        let total = retained_alloc_probe::stats();
        let appended: usize = expected_lengths.iter().sum();
        let pages: u64 = expected_pages.iter().sum();
        assert_eq!(total.appends, frames.len() as u64);
        assert_eq!(total.appended_bytes, appended as u64);
        assert_eq!(total.allocations, pages);
        assert_eq!(total.bytes, pages * node);
        assert!(
            total.bytes <= 2 * appended as u64,
            "{}->{} retained append charged {} bytes for {appended} UTF-8 bytes",
            from.as_str(),
            to.as_str(),
            total.bytes,
        );
        assert_eq!(
            total_emitted,
            expected_emitted,
            "{}->{} emitted mapping changed; the pinned denominator no longer matches",
            from.as_str(),
            to.as_str()
        );
        total
    }

    /// The frozen 160 x 96-byte streams: every text event appends exactly one
    /// 96-byte page after the inline prefix, and the aggregate page charge is
    /// 160 nodes for 15,360 UTF-8 bytes (1.25x, under the 2x text bound).
    ///
    /// The 42,511 / 41,658 / 42,880 emitted totals are pinned from the
    /// `ea1f47f` fixture and match the active end-to-end guard. They are the
    /// denominator for the per-increment `max(2 x emitted, one node)` rule, so
    /// dropping a frame cannot shrink the workload.
    #[test]
    fn retained_text_append_gate_covers_the_frozen_160_increment_streams() {
        for (from, to, expected_emitted) in [
            (Protocol::OpenAiChat, Protocol::OpenAiResponses, 42_511usize),
            (
                Protocol::AnthropicMessages,
                Protocol::OpenAiResponses,
                41_658,
            ),
            (Protocol::OpenAiResponses, Protocol::OpenAiChat, 42_880),
        ] {
            let frames = fixture::stream_frames(from);
            let (start, count) = fixture::stream_delta_scope(from);
            assert_eq!(count, fixture::STREAM_DELTAS);
            let lengths = vec![fixture::DELTA_BYTES; count];
            let pages = vec![1u64; count];
            let total = drive_retained_lane(
                from,
                to,
                &frames[..start],
                &frames[start..start + count],
                &lengths,
                &pages,
                expected_emitted,
            );
            assert_eq!(
                total.appended_bytes,
                (fixture::STREAM_DELTAS * fixture::DELTA_BYTES) as u64
            );
        }
    }

    /// Page-boundary scenarios after the inline prefix: `96/96/256` exercises
    /// a tail fill plus two pages in the 256-byte increment, and `64/96/97`
    /// fills the prefix, fills one page, then charges exactly two pages for 97
    /// bytes. Both use the actual translator rather than a buffer mirror.
    ///
    /// These are the emitting lanes only. A path that retains text but emits
    /// no downstream bytes has no wire denominator and is not asserted here;
    /// the buffer-level 2x text guard still covers its append volume.
    #[test]
    fn retained_text_append_gate_covers_page_boundary_scenarios() {
        let scenarios = [
            (vec![96usize, 96, 256], vec![1u64, 1, 2]),
            (vec![64usize, 96, 97], vec![0u64, 1, 2]),
        ];
        for (from, to) in [
            (Protocol::OpenAiChat, Protocol::OpenAiResponses),
            (Protocol::AnthropicMessages, Protocol::OpenAiResponses),
            (Protocol::OpenAiResponses, Protocol::OpenAiChat),
        ] {
            let source = fixture::stream_frames(from);
            let start = fixture::stream_delta_scope(from).0;
            for (lengths, pages) in &scenarios {
                let chunks: Vec<String> = lengths
                    .iter()
                    .enumerate()
                    .map(|(index, length)| {
                        std::iter::repeat_n(char::from(b'a' + index as u8), *length).collect()
                    })
                    .collect();
                let frames: Vec<fixture::Frame> =
                    chunks.iter().map(|text| text_frame(from, text)).collect();
                let expected_emitted = page_scenario_emitted(from, to, lengths);
                let total = drive_retained_lane(
                    from,
                    to,
                    &source[..start],
                    &frames,
                    lengths,
                    pages,
                    expected_emitted,
                );
                assert_eq!(
                    total.bytes,
                    pages.iter().sum::<u64>() * retained_page_charge()
                );
            }
        }
    }

    fn page_scenario_emitted(from: Protocol, to: Protocol, lengths: &[usize]) -> usize {
        match (from, to, lengths) {
            (Protocol::OpenAiChat, Protocol::OpenAiResponses, [96, 96, 256]) => 1_790,
            (Protocol::OpenAiChat, Protocol::OpenAiResponses, [64, 96, 97]) => 1_599,
            (Protocol::AnthropicMessages, Protocol::OpenAiResponses, [96, 96, 256]) => 937,
            (Protocol::AnthropicMessages, Protocol::OpenAiResponses, [64, 96, 97]) => 746,
            (Protocol::OpenAiResponses, Protocol::OpenAiChat, [96, 96, 256]) => 964,
            (Protocol::OpenAiResponses, Protocol::OpenAiChat, [64, 96, 97]) => 773,
            _ => panic!(
                "{}->{} has no pinned page-scenario emitted bytes",
                from.as_str(),
                to.as_str()
            ),
        }
    }

    /// The same append ledger covers the thinking buffers, which use the same
    /// `RetainedText`. Every lane below emits target reasoning frames, so the
    /// per-increment emitted-byte denominator is real.
    #[test]
    fn retained_thinking_append_gate_covers_page_boundaries() {
        let lengths = [96usize, 96, 256];
        let pages = [1u64, 1, 2];
        let chunks: Vec<String> = lengths
            .iter()
            .enumerate()
            .map(|(index, length)| {
                std::iter::repeat_n(char::from(b'm' + index as u8), *length).collect()
            })
            .collect();
        let frames: Vec<fixture::Frame> = chunks
            .iter()
            .map(|text| thinking_frame(Protocol::OpenAiChat, text))
            .collect();
        let chat = fixture::stream_frames(Protocol::OpenAiChat);
        drive_retained_lane(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &chat[..1],
            &frames,
            &lengths,
            &pages,
            thinking_scenario_emitted(Protocol::OpenAiChat, Protocol::OpenAiResponses),
        );

        let frames: Vec<fixture::Frame> = chunks
            .iter()
            .map(|text| thinking_frame(Protocol::OpenAiResponses, text))
            .collect();
        let responses = fixture::stream_frames(Protocol::OpenAiResponses);
        drive_retained_lane(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            &responses[..3],
            &frames,
            &lengths,
            &pages,
            thinking_scenario_emitted(Protocol::OpenAiResponses, Protocol::OpenAiChat),
        );

        let lifecycle = vec![
            fixture::Frame::Json(fixture::SourceFrame {
                event: Some("message_start"),
                value: json!({
                    "type": "message_start",
                    "message": {
                        "id": "msg_fixture",
                        "model": fixture::MODEL,
                        "role": "assistant",
                        "content": [],
                        "usage": {"input_tokens": 100, "output_tokens": 1},
                    }
                }),
            }),
            fixture::Frame::Json(fixture::SourceFrame {
                event: Some("content_block_start"),
                value: json!({
                    "type": "content_block_start",
                    "index": 0,
                    "content_block": {"type": "thinking", "thinking": ""}
                }),
            }),
        ];
        let frames: Vec<fixture::Frame> = chunks
            .iter()
            .map(|text| thinking_frame(Protocol::AnthropicMessages, text))
            .collect();
        drive_retained_lane(
            Protocol::AnthropicMessages,
            Protocol::OpenAiResponses,
            &lifecycle,
            &frames,
            &lengths,
            &pages,
            thinking_scenario_emitted(Protocol::AnthropicMessages, Protocol::OpenAiResponses),
        );
    }

    fn thinking_scenario_emitted(from: Protocol, to: Protocol) -> usize {
        match (from, to) {
            (Protocol::OpenAiChat, Protocol::OpenAiResponses) => 1_815,
            (Protocol::OpenAiResponses, Protocol::OpenAiChat) => 994,
            (Protocol::AnthropicMessages, Protocol::OpenAiResponses) => 1_214,
            _ => panic!(
                "{}->{} has no pinned thinking-scenario emitted bytes",
                from.as_str(),
                to.as_str()
            ),
        }
    }

    /// A `done`/final record that carries otherwise unseen text charges the
    /// append (one page for 97 bytes), while map startup and the one-time
    /// close flatten stay outside the append ledger.
    #[test]
    fn retained_done_append_and_close_flatten_are_separate() {
        let node = retained_page_charge();
        let text = "d".repeat(97);

        // Map startup: the Responses item is inserted while lifecycle frames
        // convert, before the append ledger starts.
        let mut responses = StreamTranslator::new(
            Protocol::OpenAiResponses,
            Protocol::OpenAiChat,
            fixture::MODEL,
            "resp_fixture",
        );
        retained_alloc_probe::reset();
        let (lifecycle, lifecycle_stats) = measure(|| {
            feed_frames(
                &mut responses,
                &fixture::stream_frames(Protocol::OpenAiResponses)[..3],
            )
        });
        lifecycle.expect("lifecycle converts");
        assert!(
            lifecycle_stats.bytes > 0,
            "map startup must still allocate outside the append ledger"
        );
        assert_eq!(
            retained_alloc_probe::stats(),
            retained_alloc_probe::AppendStats::default(),
            "map startup is not a retained-text append"
        );

        // A done record with no prior deltas appends the unseen text.
        let done = fixture::Frame::Json(fixture::SourceFrame {
            event: Some("response.output_text.done"),
            value: json!({
                "type": "response.output_text.done",
                "item_id": "msg_fixture",
                "output_index": 0,
                "content_index": 0,
                "text": text,
            }),
        });
        let (done, done_stats) = measure(|| feed_one(&mut responses, &done));
        let (_, done_wire) = done.expect("done converts");
        assert!(done_wire > 0);
        assert!(
            done_stats.bytes > 0,
            "the done event must allocate its output frame"
        );
        let appended = retained_alloc_probe::stats();
        assert_eq!(appended.appends, 1);
        assert_eq!(appended.appended_bytes, 97);
        assert_eq!(appended.allocations, 1);
        assert_eq!(appended.bytes, node);
        assert!(appended.bytes <= 2 * appended.appended_bytes);
        assert!(
            appended.bytes <= (2 * done_wire as u64).max(node),
            "the unseen done append must fit its emitted bytes or one node"
        );

        // The close and terminal frames do not append text.
        let close = fixture::Frame::Json(fixture::SourceFrame {
            event: Some("response.content_part.done"),
            value: json!({
                "type": "response.content_part.done",
                "item_id": "msg_fixture",
                "output_index": 0,
                "content_index": 0,
                "part": {"type": "output_text", "text": text, "annotations": []},
            }),
        });
        let before_close = retained_alloc_probe::stats();
        let (close, _) = measure(|| feed_one(&mut responses, &close));
        close.expect("close converts");
        assert_eq!(
            retained_alloc_probe::stats(),
            before_close,
            "the close record must not be charged as a retained append"
        );

        // The target Responses close flattens the page buffer once. That
        // allocation belongs to the terminal suffix, not to the append ledger.
        let mut chat = StreamTranslator::new(
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            fixture::MODEL,
            "resp_fixture",
        );
        let chat_frames = fixture::stream_frames(Protocol::OpenAiChat);
        feed_frames(&mut chat, &chat_frames[..1]).expect("chat lifecycle");
        retained_alloc_probe::reset();
        let delta = text_frame(Protocol::OpenAiChat, &text);
        let (delta, _) = measure(|| feed_one(&mut chat, &delta));
        delta.expect("text converts");
        let appended = retained_alloc_probe::stats();
        assert_eq!(appended.appended_bytes, 97);

        let finish = fixture::Frame::Json(fixture::SourceFrame {
            event: None,
            value: json!({
                "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]
            }),
        });
        let (finish, _) = measure(|| feed_one(&mut chat, &finish));
        finish.expect("finish converts");
        assert_eq!(retained_alloc_probe::stats(), appended);
        let (terminal, terminal_stats) = measure(|| feed_one(&mut chat, &fixture::Frame::Done));
        let (_, terminal_wire) = terminal.expect("done converts");
        assert!(
            terminal_wire > 0,
            "the terminal must still serialize the close and snapshot"
        );
        assert!(
            terminal_stats.bytes > 0,
            "the one-time close flatten must still allocate"
        );
        assert_eq!(
            retained_alloc_probe::stats(),
            appended,
            "the one-time close flatten must not be charged as an append"
        );
    }
}
