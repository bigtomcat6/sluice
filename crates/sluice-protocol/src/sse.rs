// SPDX-License-Identifier: Apache-2.0
//! Incremental SSE framing.

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct SseEvent {
    pub event: Option<String>,
    pub data: String,
}

/// One ordered framing result. `Truncated` marks an event discarded for
/// exceeding a bound or containing invalid UTF-8. An ordered consumer can
/// process every valid frame before it and stop before any frame after it. `feed` and
/// `finish` keep their historical event-only shape for consumers that forward
/// bytes and only need the aggregate counter.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SseItem {
    Event(SseEvent),
    Truncated,
    /// The stream began with a UTF-8 byte-order mark. Decoders that forward
    /// wire bytes cannot represent it as a field, so it is rejected at its
    /// exact position instead of being silently stripped or mis-framed.
    LeadingBom,
}

const BYTE_ORDER_MARK: &[u8] = b"\xEF\xBB\xBF";

/// Incremental SSE parser handling split chunks, CR/LF/CRLF, comments,
/// multi-line `data` fields, and a bounded line/event size.
pub struct SseDecoder {
    pending: Vec<u8>,
    /// Bytes at the start of `pending` already searched for a line terminator.
    /// A trailing CR stays at this cursor so the next chunk can complete CRLF.
    pending_scanned: usize,
    event: Option<String>,
    data: String,
    event_open: bool,
    /// Raw wire bytes of the current event, including every line terminator and
    /// every comment or ignored field. The event bound applies to this total,
    /// not only to the retained `data` fields.
    event_bytes: usize,
    /// A bound was crossed for the current event. Ignore every remaining line
    /// until its terminating blank line, then report one `Truncated`.
    discard_event: bool,
    /// The tail of a line that already crossed the line bound is still being
    /// read; ignore it through its terminator.
    skip_line: bool,
    finished: bool,
    bom_checked: bool,
    bom_rejected: bool,
    truncated_events: u64,
    /// Test-only count of bytes inspected by the line-terminator search. It
    /// pins the pending-line scan to one pass over the input instead of a
    /// rescan whenever a chunk arrives.
    #[cfg(test)]
    scanned_bytes: usize,
}

impl SseDecoder {
    /// Creates a legacy decoder that accepts a leading byte-order mark as
    /// ordinary bytes (the baseline behavior). Use [`SseDecoder::new_relay`] for
    /// the strict relay precommit mode that rejects the BOM at its exact
    /// position.
    pub fn new() -> Self {
        Self {
            pending: Vec::new(),
            pending_scanned: 0,
            event: None,
            data: String::new(),
            event_open: false,
            event_bytes: 0,
            discard_event: false,
            skip_line: false,
            finished: false,
            bom_checked: true,
            bom_rejected: false,
            truncated_events: 0,
            #[cfg(test)]
            scanned_bytes: 0,
        }
    }

    /// Creates a strict decoder for the validated relay precommit. The decoder
    /// rejects a leading UTF-8 byte-order mark before any frame is dispatched.
    pub fn new_relay() -> Self {
        Self {
            pending: Vec::new(),
            pending_scanned: 0,
            event: None,
            data: String::new(),
            event_open: false,
            event_bytes: 0,
            discard_event: false,
            skip_line: false,
            finished: false,
            bom_checked: false,
            bom_rejected: false,
            truncated_events: 0,
            #[cfg(test)]
            scanned_bytes: 0,
        }
    }

    /// Feed a chunk and return framed events, dropping any over-bound frame.
    ///
    /// This is the historical shape used by byte-forwarding consumers; use
    /// [`SseDecoder::feed_ordered`] when the position of a truncation matters.
    pub fn feed(&mut self, chunk: &[u8]) -> Vec<SseEvent> {
        events_only(self.feed_ordered(chunk))
    }

    /// Feed a chunk and return items in stream order, including a `Truncated`
    /// marker at the exact position an over-bound line or event was discarded.
    ///
    /// Bounds are enforced on the logical line/event, so the same wire bytes
    /// produce the same items regardless of how they were split into chunks.
    pub fn feed_ordered(&mut self, chunk: &[u8]) -> Vec<SseItem> {
        if self.bom_rejected {
            return Vec::new();
        }
        match self.bom_checked {
            true => self.feed_checked(chunk),
            false => self.feed_unchecked_bom(chunk),
        }
    }

    /// Resolve a possible leading BOM before framing any line. The bytes stay
    /// buffered until the prefix is decided, because a chunk split inside the
    /// mark must not be mistaken for ordinary field bytes.
    fn feed_unchecked_bom(&mut self, chunk: &[u8]) -> Vec<SseItem> {
        self.pending.extend_from_slice(chunk);
        if self.pending.len() >= BYTE_ORDER_MARK.len() {
            self.bom_checked = true;
            if self.pending.starts_with(BYTE_ORDER_MARK) {
                self.pending.clear();
                self.pending_scanned = 0;
                self.bom_rejected = true;
                return vec![SseItem::LeadingBom];
            }
        } else if !self.pending.is_empty() && !BYTE_ORDER_MARK.starts_with(&self.pending) {
            self.bom_checked = true;
        } else {
            return Vec::new();
        }
        let mut out = Vec::new();
        self.frame_pending(&mut out);
        self.finish_partial_line();
        out
    }

    fn feed_checked(&mut self, chunk: &[u8]) -> Vec<SseItem> {
        let mut out = Vec::new();
        if self.pending.is_empty() {
            // The common relay case hands over a complete record. Frame it in
            // place and copy only an incomplete trailing line into `pending`.
            let (consumed, scanned) = self.frame_buffer(chunk, 0, &mut out);
            self.pending_scanned = scanned;
            self.pending.extend_from_slice(&chunk[consumed..]);
        } else {
            self.pending.extend_from_slice(chunk);
            self.frame_pending(&mut out);
        }
        self.finish_partial_line();
        out
    }

    fn frame_pending(&mut self, out: &mut Vec<SseItem>) {
        let pending = std::mem::take(&mut self.pending);
        let (consumed, scanned) = self.frame_buffer(&pending, self.pending_scanned, out);
        if consumed == 0 {
            self.pending = pending;
            self.pending_scanned = scanned;
        } else if consumed == pending.len() {
            // Reuse the buffer for the next complete record rather than
            // allocating a fresh one.
            let mut pending = pending;
            pending.clear();
            self.pending = pending;
            self.pending_scanned = 0;
        } else {
            let mut pending = pending;
            pending.drain(..consumed);
            self.pending = pending;
            self.pending_scanned = scanned;
        }
    }

    /// Frame every complete line in `buffer` without copying it. `scan_from` is
    /// the offset where the search for the next terminator resumes; earlier
    /// bytes were already searched and cannot contain a terminator except a
    /// trailing CR left for CRLF resolution. Returns the number of bytes
    /// consumed and the scan cursor relative to the unconsumed remainder, which
    /// is an incomplete line or a trailing CR that may still become CRLF.
    fn frame_buffer(
        &mut self,
        buffer: &[u8],
        scan_from: usize,
        out: &mut Vec<SseItem>,
    ) -> (usize, usize) {
        let mut start = 0;
        let mut scan = scan_from.min(buffer.len());
        while start < buffer.len() {
            let found = buffer[scan..]
                .iter()
                .position(|b| *b == b'\n' || *b == b'\r');
            #[cfg(test)]
            {
                self.scanned_bytes += found.map_or(buffer.len() - scan, |rel| rel + 1);
            }
            let Some(rel) = found else {
                return (start, buffer.len() - start);
            };
            let pos = scan + rel;
            // A trailing CR may be the first half of CRLF; wait for the next
            // byte, leaving the cursor on that CR so it is revisited.
            if buffer[pos] == b'\r' && pos + 1 == buffer.len() {
                return (start, pos - start);
            }
            // Enforce the line bound on complete lines too, not only on a line
            // still growing in `pending`. Otherwise one large chunk would be
            // accepted while the same bytes split across chunks would not.
            let over_line_bound = pos - start > MAX_SSE_LINE_BYTES;
            let line = &buffer[start..pos];
            let mut consumed = pos + 1;
            if buffer[pos] == b'\r' && buffer.get(pos + 1) == Some(&b'\n') {
                consumed += 1;
            }
            let line_bytes = consumed - start;
            start = consumed;
            scan = start;
            if self.skip_line {
                // This terminator ends the tail of an already over-bound line.
                self.skip_line = false;
                continue;
            }
            if line.is_empty() {
                // The blank separator closes the event: report one truncation
                // for a discarded event or dispatch a valid one.
                if self.discard_event {
                    self.finish_discarded_event(out);
                } else {
                    self.event_bytes = 0;
                    if let Some(item) = self.dispatch() {
                        out.push(item);
                    }
                }
                continue;
            }
            if self.discard_event {
                // A discarded event never translates a suffix, including a
                // usage-only data line, before its blank separator.
                continue;
            }
            if over_line_bound {
                self.begin_event_discard();
                continue;
            }
            self.event_bytes = self.event_bytes.saturating_add(line_bytes);
            if self.event_bytes > MAX_SSE_EVENT_BYTES {
                self.begin_event_discard();
                continue;
            }
            // The line is processed directly from the read buffer; only the
            // retained event data is copied.
            self.process_line(line);
        }
        (start, 0)
    }

    fn finish_partial_line(&mut self) {
        let trailing_cr = self.pending.ends_with(b"\r");
        if self.pending.len() - usize::from(trailing_cr) > MAX_SSE_LINE_BYTES {
            self.pending.clear();
            self.pending_scanned = 0;
            // Even when skipping the line, resolve CR vs. CRLF on the next read.
            if trailing_cr {
                self.pending.push(b'\r');
            }
            self.skip_line = true;
            self.begin_event_discard();
        }
    }

    /// Number of over-bound or invalid UTF-8 events discarded. Read by the same-protocol
    /// normalizer; ordered consumers get the exact position from [`SseItem`].
    pub fn truncated_events(&self) -> u64 {
        self.truncated_events
    }

    /// At EOF a trailing CR is a line ending, not a partial CRLF. It may
    /// complete the blank line which frames an event.
    pub fn finish_framed(&mut self) -> Vec<SseEvent> {
        events_only(self.finish_framed_ordered())
    }

    /// Ordered variant of [`SseDecoder::finish_framed`].
    pub fn finish_framed_ordered(&mut self) -> Vec<SseItem> {
        if self.pending.ends_with(b"\r") {
            self.feed_ordered(b"\n")
        } else {
            Vec::new()
        }
    }

    /// Call after `finish_framed_ordered` to detect a partial line or an event
    /// that was never closed by a blank line. Neither is a framed EOF.
    pub fn has_unframed_tail(&self) -> bool {
        !self.pending.is_empty() || self.event_open || self.skip_line || self.discard_event
    }

    /// Also salvage an unterminated tail for observation (e.g. usage). An
    /// event from that tail is not evidence of protocol completion.
    pub fn finish(&mut self) -> Vec<SseEvent> {
        events_only(self.finish_ordered())
    }

    /// Ordered variant of [`SseDecoder::finish`].
    pub fn finish_ordered(&mut self) -> Vec<SseItem> {
        if self.finished {
            return Vec::new();
        }
        self.finished = true;
        let mut out = self.finish_framed_ordered();
        if !self.pending.is_empty() && !self.skip_line {
            let line = std::mem::take(&mut self.pending);
            if !self.discard_event {
                if line.len() > MAX_SSE_LINE_BYTES {
                    self.begin_event_discard();
                } else {
                    self.event_bytes = self.event_bytes.saturating_add(line.len());
                    if self.event_bytes > MAX_SSE_EVENT_BYTES {
                        self.begin_event_discard();
                    } else {
                        self.process_line(&line);
                    }
                }
            }
        }
        self.pending.clear();
        self.pending_scanned = 0;
        if self.discard_event {
            // An over-bound event that never reached its blank separator is
            // still truncated, and still reports exactly one ordered marker.
            self.finish_discarded_event(&mut out);
        } else if self.data_has_content() || self.event.is_some() {
            if let Some(item) = self.dispatch() {
                out.push(item);
            }
        }
        out
    }

    fn data_has_content(&self) -> bool {
        !self.data.is_empty()
    }

    /// Forget every byte of the event currently being accumulated. Its suffix
    /// must not become a new event before the terminating blank line.
    fn begin_event_discard(&mut self) {
        self.event = None;
        self.data.clear();
        self.event_open = false;
        self.event_bytes = 0;
        self.discard_event = true;
    }

    /// Close the discarded event at its blank separator or EOF and report its
    /// one ordered truncation marker.
    fn finish_discarded_event(&mut self, out: &mut Vec<SseItem>) {
        self.discard_event = false;
        self.skip_line = false;
        self.event_bytes = 0;
        self.truncated_events += 1;
        out.push(SseItem::Truncated);
    }

    fn process_line(&mut self, line: &[u8]) {
        // Lossy replacements could expand retained data past the wire bound.
        let Ok(text) = std::str::from_utf8(line) else {
            self.begin_event_discard();
            return;
        };
        if text.starts_with(':') {
            return;
        }
        let (field, value) = match text.find(':') {
            Some(idx) => {
                let mut value = &text[idx + 1..];
                if let Some(stripped) = value.strip_prefix(' ') {
                    value = stripped;
                }
                (&text[..idx], value)
            }
            None => (text, ""),
        };
        self.event_open |= matches!(field, "event" | "data");
        match field {
            "event" => self.event = Some(value.to_string()),
            "data" => {
                if !self.data.is_empty() {
                    self.data.push('\n');
                }
                self.data.push_str(value);
            }
            _ => {}
        }
    }

    fn dispatch(&mut self) -> Option<SseItem> {
        self.event_open = false;
        self.event_bytes = 0;
        let event = self.event.take();
        let data = std::mem::take(&mut self.data);
        if data.is_empty() {
            return None;
        }
        Some(SseItem::Event(SseEvent { event, data }))
    }
}

fn events_only(items: Vec<SseItem>) -> Vec<SseEvent> {
    items
        .into_iter()
        .filter_map(|item| match item {
            SseItem::Event(event) => Some(event),
            SseItem::Truncated | SseItem::LeadingBom => None,
        })
        .collect()
}

// One 5 MiB assistant image is about 7 MiB as bare base64 inside a single SSE
// data line. Both bounds match the encoder's 16 MiB retained-state budget so a
// complete image event fits without widening any other stream budget.
pub const MAX_SSE_LINE_BYTES: usize = 16 * 1024 * 1024;
pub const MAX_SSE_EVENT_BYTES: usize = 16 * 1024 * 1024;

/// Encode one SSE event. `data` must be the exact event payload (no newline
/// inside unless multi-line). A trailing blank line is appended.
pub fn encode_event(event: Option<&str>, data: &str) -> Vec<u8> {
    let mut out = Vec::with_capacity(data.len() + 16);
    if let Some(e) = event {
        out.extend_from_slice(b"event: ");
        out.extend_from_slice(e.as_bytes());
        out.push(b'\n');
    }
    for line in data.split('\n') {
        out.extend_from_slice(b"data: ");
        out.extend_from_slice(line.as_bytes());
        out.push(b'\n');
    }
    out.push(b'\n');
    out
}

impl Default for SseDecoder {
    fn default() -> Self {
        Self::new()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn oversized_line_frame(padding: usize) -> Vec<u8> {
        let mut frame = b"data: {\"pad\":\"".to_vec();
        frame.extend(std::iter::repeat_n(b'x', padding));
        frame.extend_from_slice(b"\"}\n\n");
        frame
    }

    fn ordered(parts: &[&[u8]]) -> Vec<SseItem> {
        let mut decoder = SseDecoder::new();
        let mut out = Vec::new();
        for part in parts {
            out.extend(decoder.feed_ordered(part));
        }
        out
    }

    fn run_partition(decoder: &mut SseDecoder, wire: &[u8], pattern: &[usize]) -> Vec<SseItem> {
        let mut items = Vec::new();
        let mut offset = 0;
        let mut index = 0;
        while offset < wire.len() {
            let take = pattern[index % pattern.len()].min(wire.len() - offset);
            items.extend(decoder.feed_ordered(&wire[offset..offset + take]));
            offset += take;
            index += 1;
        }
        items.extend(decoder.finish_ordered());
        items
    }

    #[test]
    fn pending_line_scanning_is_proportional_to_the_input_bytes() {
        let mut wire = b"data: ".to_vec();
        wire.extend(std::iter::repeat_n(b'x', 2048));
        wire.extend_from_slice(b"\r\n\r\n");
        for relay in [false, true] {
            for chunk_size in [1, 3, 17] {
                let mut decoder = if relay {
                    SseDecoder::new_relay()
                } else {
                    SseDecoder::new()
                };
                let mut items = Vec::new();
                for chunk in wire.chunks(chunk_size) {
                    items.extend(decoder.feed_ordered(chunk));
                }
                items.extend(decoder.finish_ordered());
                assert_eq!(items.len(), 1, "relay {relay}, chunk size {chunk_size}");
                assert_eq!(decoder.truncated_events(), 0);
                // Each byte is searched once, plus a second look only for a CR
                // that ended a chunk and might pair with an LF. A pending scan
                // that restarted at byte zero would grow quadratically with the
                // number of chunks.
                assert!(
                    decoder.scanned_bytes <= 2 * wire.len() + 2,
                    "relay {relay}, chunk size {chunk_size}: scanned {} bytes for {} input bytes",
                    decoder.scanned_bytes,
                    wire.len()
                );
            }
        }
    }

    #[test]
    fn chunk_partitions_keep_split_crlf_and_long_lines_identical() {
        let mut wire = b"event: alpha\r\ndata: ".to_vec();
        wire.extend(std::iter::repeat_n(b'a', 257));
        wire.extend_from_slice(b"\rdata: second\r\n\r\n");
        wire.extend_from_slice(b"event: beta\r\ndata: ");
        wire.extend(std::iter::repeat_n(b'b', 129));
        wire.extend_from_slice(b"\r\n\r\n");
        wire.extend_from_slice(b"data: tail\r");
        let expected = run_partition(&mut SseDecoder::new(), &wire, &[wire.len()]);
        assert_eq!(
            expected,
            vec![
                SseItem::Event(SseEvent {
                    event: Some("alpha".to_owned()),
                    data: format!("{}\nsecond", "a".repeat(257)),
                }),
                SseItem::Event(SseEvent {
                    event: Some("beta".to_owned()),
                    data: "b".repeat(129),
                }),
                SseItem::Event(SseEvent {
                    event: None,
                    data: "tail".to_owned(),
                }),
            ]
        );
        // These patterns split CRLF, bare CR, and line endings across chunks
        // while the long line is pending, including the final trailing CR.
        for pattern in [
            vec![1usize],
            vec![2],
            vec![3],
            vec![7, 1, 5],
            vec![64],
            vec![wire.len() - 1],
            vec![wire.len() - 2],
        ] {
            assert_eq!(
                run_partition(&mut SseDecoder::new(), &wire, &pattern),
                expected,
                "pattern {pattern:?}"
            );
        }
    }

    #[test]
    fn split_initial_byte_order_mark_keeps_relay_and_legacy_results() {
        let wire = b"\xEF\xBB\xBF: prelude\r\ndata: {\"ok\":1}\r\n\r\ndata: tail";
        let expected_legacy = vec![
            SseItem::Event(SseEvent {
                event: None,
                data: "{\"ok\":1}".to_owned(),
            }),
            SseItem::Event(SseEvent {
                event: None,
                data: "tail".to_owned(),
            }),
        ];
        for pattern in [
            vec![1usize],
            vec![2],
            vec![1, 2, 1],
            vec![3, 5],
            vec![wire.len()],
        ] {
            let mut relay = SseDecoder::new_relay();
            let items = run_partition(&mut relay, wire, &pattern);
            assert_eq!(
                items,
                vec![SseItem::LeadingBom],
                "relay pattern {pattern:?}"
            );
            assert!(
                relay.feed(b"data: {\"ok\":2}\n\n").is_empty(),
                "relay stays rejected after pattern {pattern:?}"
            );

            let mut legacy = SseDecoder::new();
            assert_eq!(
                run_partition(&mut legacy, wire, &pattern),
                expected_legacy,
                "legacy pattern {pattern:?}"
            );
        }
    }

    #[test]
    fn ordered_feed_reports_the_truncation_position_between_events() {
        let mut wire = b"data: {\"ok\":1}\n\n".to_vec();
        wire.extend(oversized_line_frame(MAX_SSE_LINE_BYTES));
        wire.extend_from_slice(b"data: {\"ok\":2}\n\n");

        for split in [wire.len(), wire.len() / 2, wire.len() / 3, wire.len() - 2] {
            let items = ordered(&[&wire[..split], &wire[split..]]);
            assert_eq!(items.len(), 3, "split at {split}");
            assert!(
                matches!(&items[0], SseItem::Event(event) if event.data == "{\"ok\":1}"),
                "valid prefix must be delivered before the truncation at split {split}: {items:?}"
            );
            assert_eq!(items[1], SseItem::Truncated, "split at {split}");
            assert!(
                matches!(&items[2], SseItem::Event(event) if event.data == "{\"ok\":2}"),
                "the marker must keep its stream position at split {split}: {items:?}"
            );
        }

        let items = ordered(&[&wire]);
        assert_eq!(items.len(), 3);
        assert_eq!(items[1], SseItem::Truncated);
    }

    #[test]
    fn line_bound_is_independent_of_chunk_partition() {
        let frame = oversized_line_frame(MAX_SSE_LINE_BYTES);
        // The gateway's real 64 KiB read splits are covered by the dedicated
        // large-SSE integration test; this unit test keeps the in-place and
        // one-chunk-boundary partitions without re-scanning a 16 MiB line in
        // thousands of debug-build chunks.
        for chunk_size in [frame.len(), MAX_SSE_LINE_BYTES] {
            let items = ordered(&frame.chunks(chunk_size).collect::<Vec<&[u8]>>());
            assert_eq!(
                items,
                vec![SseItem::Truncated],
                "chunk size {chunk_size} must produce one truncation marker"
            );

            let mut decoder = SseDecoder::new();
            let mut events = Vec::new();
            for chunk in frame.chunks(chunk_size) {
                events.extend(decoder.feed(chunk));
            }
            assert!(events.is_empty(), "chunk size {chunk_size}");
            assert_eq!(decoder.truncated_events(), 1, "chunk size {chunk_size}");
        }
    }

    #[test]
    fn a_leading_byte_order_mark_is_rejected_only_by_the_relay_decoder() {
        let wire = b"\xEF\xBB\xBF: prelude\n\ndata: {\"ok\":1}\n\n".to_vec();
        for split in [wire.len(), 1, 2, 3, 4] {
            let mut decoder = SseDecoder::new_relay();
            let mut items = decoder.feed_ordered(&wire[..split]);
            items.extend(decoder.feed_ordered(&wire[split..]));
            assert_eq!(
                items,
                vec![SseItem::LeadingBom],
                "split at {split} must reject the BOM before dispatch"
            );
        }
        // The legacy decoder keeps its baseline behavior: the BOM is just a
        // prefix of the first line, which is then ignored like any unknown
        // field, and later frames still arrive.
        for split in [wire.len(), 1, 2, 3, 4] {
            let mut decoder = SseDecoder::new();
            let mut items = decoder.feed_ordered(&wire[..split]);
            items.extend(decoder.feed_ordered(&wire[split..]));
            assert_eq!(
                items,
                vec![SseItem::Event(SseEvent {
                    event: None,
                    data: "{\"ok\":1}".to_owned(),
                })],
                "split at {split} must keep the legacy BOM handling"
            );
        }
        let mut decoder = SseDecoder::new_relay();
        assert!(decoder.feed(b"data: {\"ok\":1}\n\n").len() == 1);
        assert_eq!(decoder.truncated_events(), 0);
    }

    #[test]
    fn event_bound_is_reported_at_dispatch_with_the_valid_prefix_intact() {
        // Each line is under the line bound; together they exceed the event
        // bound, so truncation is detected when the event is dispatched.
        let line = "x".repeat(MAX_SSE_EVENT_BYTES / 4 + 1);
        let mut wire = b"data: {\"ok\":1}\n\n".to_vec();
        for _ in 0..4 {
            wire.extend_from_slice(format!("data: {line}\n").as_bytes());
        }
        wire.push(b'\n');

        for split in [wire.len(), wire.len() / 2] {
            let items = ordered(&[&wire[..split], &wire[split..]]);
            assert!(
                matches!(&items[0], SseItem::Event(event) if event.data == "{\"ok\":1}"),
                "split at {split}: {items:?}"
            );
            assert_eq!(items[1], SseItem::Truncated, "split at {split}");
            assert_eq!(items.len(), 2, "split at {split}");
        }
    }
}
