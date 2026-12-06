// SPDX-License-Identifier: Apache-2.0
//! Incremental NDJSON framing for Ollama's `/api/chat` stream.
//!
//! Ollama sends one JSON object per line and ends at the first `"done": true`
//! line. This decoder owns only framing: it keeps a bounded partial line so a
//! connection split anywhere (including inside a multi-byte character) yields
//! the same lines, and it reports an over-long line at the exact stream
//! position instead of buffering it.

/// One ordered framing result. `Truncated` marks an over-bound line: valid
/// lines before it are delivered, and no line after it is.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum NdjsonItem {
    Line(String),
    Truncated,
}

pub struct NdjsonDecoder {
    pending: Vec<u8>,
    skip_line: bool,
    finished: bool,
    truncated_lines: u64,
}

impl NdjsonDecoder {
    pub fn new() -> Self {
        Self {
            pending: Vec::new(),
            skip_line: false,
            finished: false,
            truncated_lines: 0,
        }
    }

    /// Feed a chunk and return complete lines in stream order. A trailing
    /// partial line is retained for the next chunk. Once a line crosses the
    /// bound its remaining bytes are scanned and discarded without copying, so
    /// one oversized line produces exactly one [`NdjsonItem::Truncated`] no
    /// matter where the chunks split it.
    pub fn feed(&mut self, chunk: &[u8]) -> Vec<NdjsonItem> {
        let mut out = Vec::new();
        let mut rest = chunk;
        loop {
            if self.skip_line {
                let Some(pos) = rest.iter().position(|b| *b == b'\n') else {
                    return out;
                };
                self.skip_line = false;
                rest = &rest[pos + 1..];
                continue;
            }
            let Some(pos) = rest.iter().position(|b| *b == b'\n') else {
                if self.pending.len() + rest.len() > MAX_NDJSON_LINE_BYTES {
                    self.pending.clear();
                    self.skip_line = true;
                    self.truncated_lines += 1;
                    out.push(NdjsonItem::Truncated);
                } else {
                    self.pending.extend_from_slice(rest);
                }
                return out;
            };
            let over_bound = self.pending.len() + pos > MAX_NDJSON_LINE_BYTES;
            if over_bound {
                self.pending.clear();
                self.truncated_lines += 1;
                out.push(NdjsonItem::Truncated);
            } else {
                self.pending.extend_from_slice(&rest[..pos]);
                let mut line = std::mem::take(&mut self.pending);
                if line.last() == Some(&b'\r') {
                    line.pop();
                }
                if !line.is_empty() {
                    out.push(NdjsonItem::Line(
                        String::from_utf8_lossy(&line).into_owned(),
                    ));
                }
            }
            rest = &rest[pos + 1..];
        }
    }

    /// At EOF a non-empty remainder is a complete final line without its
    /// newline. An over-long remainder is a truncation, not a line.
    pub fn finish(&mut self) -> Vec<NdjsonItem> {
        if self.finished {
            return Vec::new();
        }
        self.finished = true;
        let mut out = Vec::new();
        if self.pending.len() > MAX_NDJSON_LINE_BYTES {
            self.pending.clear();
            self.truncated_lines += 1;
            out.push(NdjsonItem::Truncated);
        } else if !self.pending.is_empty() && !self.skip_line {
            let mut line = std::mem::take(&mut self.pending);
            if line.last() == Some(&b'\r') {
                line.pop();
            }
            if !line.is_empty() {
                out.push(NdjsonItem::Line(
                    String::from_utf8_lossy(&line).into_owned(),
                ));
            }
        }
        self.pending.clear();
        out
    }

    pub fn truncated_lines(&self) -> u64 {
        self.truncated_lines
    }
}

impl Default for NdjsonDecoder {
    fn default() -> Self {
        Self::new()
    }
}

/// Maximum logical line size, matching the SSE line bound.
pub const MAX_NDJSON_LINE_BYTES: usize = 256 * 1024;

#[cfg(test)]
mod tests {
    use super::*;

    fn collect(parts: &[&[u8]]) -> Vec<NdjsonItem> {
        let mut decoder = NdjsonDecoder::new();
        let mut out = Vec::new();
        for part in parts {
            out.extend(decoder.feed(part));
        }
        out.extend(decoder.finish());
        out
    }

    #[test]
    fn split_chunks_and_half_lines_produce_identical_lines() {
        let wire = "{\"a\":1}\n{\"b\":\"Ω\"}\n".as_bytes();
        let whole = collect(&[wire]);
        for split in 1..wire.len() {
            assert_eq!(collect(&[&wire[..split], &wire[split..]]), whole);
        }
        for size in [1usize, 2, 3, 5] {
            let chunks: Vec<&[u8]> = wire.chunks(size).collect();
            assert_eq!(collect(&chunks), whole);
        }
        assert_eq!(
            whole,
            vec![
                NdjsonItem::Line("{\"a\":1}".into()),
                NdjsonItem::Line("{\"b\":\"Ω\"}".into())
            ]
        );
    }

    #[test]
    fn final_line_without_newline_is_still_complete_at_eof() {
        assert_eq!(
            collect(&[b"{\"done\":true}"]),
            vec![NdjsonItem::Line("{\"done\":true}".into())]
        );
    }

    #[test]
    fn overlong_line_reports_position_and_drops_only_that_line() {
        let mut wire = b"{\"ok\":1}\n".to_vec();
        wire.extend(std::iter::repeat_n(b'x', MAX_NDJSON_LINE_BYTES + 1));
        wire.extend_from_slice(b"\n{\"ok\":2}\n");
        for split in [wire.len(), wire.len() / 2, 4096] {
            let items = collect(&wire.chunks(split).collect::<Vec<&[u8]>>());
            assert_eq!(
                items,
                vec![
                    NdjsonItem::Line("{\"ok\":1}".into()),
                    NdjsonItem::Truncated,
                    NdjsonItem::Line("{\"ok\":2}".into())
                ],
                "split {split}"
            );
        }
    }

    #[test]
    fn one_oversized_line_reports_exactly_one_truncation_at_any_segmentation() {
        let mut wire = Vec::new();
        wire.extend(std::iter::repeat_n(b'x', MAX_NDJSON_LINE_BYTES * 5));
        wire.push(b'\n');
        wire.extend_from_slice(b"{\"ok\":2}\n");
        for split in [
            wire.len(),
            MAX_NDJSON_LINE_BYTES,
            MAX_NDJSON_LINE_BYTES / 2,
            4096,
        ] {
            let items = collect(&wire.chunks(split).collect::<Vec<&[u8]>>());
            assert_eq!(
                items,
                vec![NdjsonItem::Truncated, NdjsonItem::Line("{\"ok\":2}".into())],
                "split {split}"
            );
        }
    }

    #[test]
    fn pending_partial_line_stays_bounded_while_discarding() {
        let mut decoder = NdjsonDecoder::new();
        let oversized = vec![b'x'; MAX_NDJSON_LINE_BYTES * 4];
        let mut items = Vec::new();
        for chunk in oversized.chunks(MAX_NDJSON_LINE_BYTES / 2) {
            items.extend(decoder.feed(chunk));
            assert!(
                decoder.pending.len() <= MAX_NDJSON_LINE_BYTES,
                "pending grew to {} bytes",
                decoder.pending.len()
            );
        }
        assert_eq!(items, vec![NdjsonItem::Truncated]);
        items.extend(decoder.feed(b"\n{\"ok\":3}\n"));
        items.extend(decoder.finish());
        assert_eq!(
            items,
            vec![NdjsonItem::Truncated, NdjsonItem::Line("{\"ok\":3}".into())]
        );
    }

    #[test]
    fn overlong_partial_line_at_eof_reports_one_truncation() {
        let mut decoder = NdjsonDecoder::new();
        let mut items = decoder.feed(&vec![b'x'; MAX_NDJSON_LINE_BYTES + 1]);
        items.extend(decoder.finish());
        items.extend(decoder.finish());
        assert_eq!(items, vec![NdjsonItem::Truncated]);
    }
}
