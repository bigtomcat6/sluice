//! Little-endian wire protocol shared with the Go Core package
//! `internal/privacy/pii/guardort`.
//!
//! One frame is:
//!
//! ```text
//! u16 version
//! u16 kind
//! u32 payload length
//! u64 request id
//! payload
//! ```
//!
//! The payload length is validated against the expected message's fixed bound
//! before the payload vector is allocated. Only token ids travel from Core to
//! helper; no text, offsets, labels or detection results are accepted.

use std::fmt;
use std::io::{self, Read};

/// The only accepted wire version.
pub const VERSION: u16 = 1;

/// The pinned model's output width and fixed BIO label order.
pub const LABEL_COUNT: usize = 21;

/// One independent window: 510 content ids plus the leading <s> and trailing
/// </s>.
pub const MAX_WINDOW: usize = 510 + 2;

/// The pinned tokenizer's vocabulary.
pub const VOCAB: u32 = 40_003;

pub const HEADER_SIZE: usize = 16;
pub const MAX_PAYLOAD: usize = 64 << 10;
pub const MAX_HELLO: usize = 1 << 10;
pub const MAX_LABEL: usize = 32;

pub const KIND_HELLO: u16 = 1;
pub const KIND_REQUEST: u16 = 2;
pub const KIND_LOGITS: u16 = 3;
pub const KIND_ERROR: u16 = 4;

/// The only recoverable error code: this request was unreadable and the
/// helper is still healthy.
pub const REFUSAL_BAD_REQUEST: u16 = 1;

pub const LABELS: [&str; LABEL_COUNT] = [
    "O",
    "B-email",
    "I-email",
    "B-phone",
    "I-phone",
    "B-account",
    "I-account",
    "B-payment_card",
    "I-payment_card",
    "B-ip_address",
    "I-ip_address",
    "B-url",
    "I-url",
    "B-common_secret",
    "I-common_secret",
    "B-private_address",
    "I-private_address",
    "B-private_date",
    "I-private_date",
    "B-private_person",
    "I-private_person",
];

/// A malformed or impossible frame. No peer bytes, paths or counts are kept.
#[derive(Debug)]
pub enum ProtocolError {
    /// The frame itself violates the protocol.
    Frame(&'static str),
    /// The stream failed.
    Io(io::Error),
}

impl fmt::Display for ProtocolError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Frame(reason) => write!(f, "protocol frame error: {reason}"),
            Self::Io(_) => f.write_str("protocol io error"),
        }
    }
}

impl std::error::Error for ProtocolError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Io(error) => Some(error),
            Self::Frame(_) => None,
        }
    }
}

impl From<io::Error> for ProtocolError {
    fn from(error: io::Error) -> Self {
        Self::Io(error)
    }
}

#[derive(Debug)]
pub struct Frame {
    pub id: u64,
    pub payload: Vec<u8>,
}

/// The one frame shape expected next. Kind, echoed id and payload bounds are
/// checked from the header before the body is read or allocated.
#[derive(Clone, Copy)]
pub struct FrameLimit {
    pub kind: u16,
    pub min_payload: usize,
    pub max_payload: usize,
    pub id_nonzero: bool,
}

/// One request carries one window: shape and ids only.
pub const REQUEST_LIMIT: FrameLimit = FrameLimit {
    kind: KIND_REQUEST,
    min_payload: 4 + 4,
    max_payload: 4 + 4 * MAX_WINDOW,
    id_nonzero: true,
};

/// Reads one frame. Clean EOF before a header returns `Ok(None)`; a partial
/// header/payload is an error. Version, expected kind, id and the message's
/// payload bounds are checked before the payload is allocated.
pub fn read_frame<R: Read>(
    source: &mut R,
    limit: FrameLimit,
) -> Result<Option<Frame>, ProtocolError> {
    let mut header = [0u8; HEADER_SIZE];
    let mut filled = 0usize;
    while filled < HEADER_SIZE {
        match source.read(&mut header[filled..]) {
            Ok(0) if filled == 0 => return Ok(None),
            Ok(0) => return Err(ProtocolError::Frame("truncated header")),
            Ok(n) => filled += n,
            Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
            Err(error) => return Err(ProtocolError::Io(error)),
        }
    }
    let version = u16::from_le_bytes([header[0], header[1]]);
    let kind = u16::from_le_bytes([header[2], header[3]]);
    let length = u32::from_le_bytes([header[4], header[5], header[6], header[7]]);
    let id = u64::from_le_bytes([
        header[8], header[9], header[10], header[11], header[12], header[13], header[14],
        header[15],
    ]);
    if version != VERSION {
        return Err(ProtocolError::Frame("version"));
    }
    if kind != limit.kind {
        return Err(ProtocolError::Frame("kind"));
    }
    if id == 0 && limit.id_nonzero {
        return Err(ProtocolError::Frame("id"));
    }
    let length = length as usize;
    if length == 0
        || length > MAX_PAYLOAD
        || length < limit.min_payload
        || length > limit.max_payload
        || (kind == KIND_REQUEST && !length.is_multiple_of(4))
    {
        return Err(ProtocolError::Frame("length"));
    }
    let mut payload = vec![0u8; length];
    source.read_exact(&mut payload).map_err(|error| {
        if error.kind() == io::ErrorKind::UnexpectedEof {
            ProtocolError::Frame("truncated payload")
        } else {
            ProtocolError::Io(error)
        }
    })?;
    Ok(Some(Frame { id, payload }))
}

/// Serializes one frame. Every caller builds a bounded payload first.
pub fn encode_frame(kind: u16, id: u64, payload: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(HEADER_SIZE + payload.len());
    out.extend_from_slice(&VERSION.to_le_bytes());
    out.extend_from_slice(&kind.to_le_bytes());
    out.extend_from_slice(&(payload.len() as u32).to_le_bytes());
    out.extend_from_slice(&id.to_le_bytes());
    out.extend_from_slice(payload);
    out
}

/// The hello payload names the fixed BIO order, so the Core can prove this
/// helper belongs to the pinned detector before sending a window.
pub fn hello_payload() -> Vec<u8> {
    let mut out = Vec::with_capacity(2 + LABEL_COUNT * 8);
    out.extend_from_slice(&(LABEL_COUNT as u16).to_le_bytes());
    for label in LABELS {
        debug_assert!(label.len() <= MAX_LABEL);
        out.extend_from_slice(&(label.len() as u16).to_le_bytes());
        out.extend_from_slice(label.as_bytes());
    }
    debug_assert!(out.len() <= MAX_HELLO);
    out
}

/// Decodes one single-window request: shape [1, seq], then `seq` little-endian
/// u32 token ids. The declared shape and payload length must agree before the
/// ids vector is built.
pub fn decode_request(payload: &[u8]) -> Result<(u16, Vec<u32>), ProtocolError> {
    if payload.len() < 4 {
        return Err(ProtocolError::Frame("request short"));
    }
    let rows = u16::from_le_bytes([payload[0], payload[1]]) as usize;
    let seq = u16::from_le_bytes([payload[2], payload[3]]) as usize;
    if rows != 1 || seq == 0 || seq > MAX_WINDOW {
        return Err(ProtocolError::Frame("request shape"));
    }
    if payload.len() != 4 + 4 * rows * seq {
        return Err(ProtocolError::Frame("request length"));
    }
    let mut ids = Vec::with_capacity(seq);
    for chunk in payload[4..].chunks_exact(4) {
        let id = u32::from_le_bytes([chunk[0], chunk[1], chunk[2], chunk[3]]);
        if id >= VOCAB {
            return Err(ProtocolError::Frame("request id"));
        }
        ids.push(id);
    }
    Ok((seq as u16, ids))
}

/// Encodes one logits reply for the request that was sent: the echoed shape,
/// the declared float count, then the row-major f32 values. Only finite values
/// are sent.
pub fn encode_logits(id: u64, seq: u16, logits: &[f32]) -> Result<Vec<u8>, ProtocolError> {
    let seq = seq as usize;
    if seq == 0 || seq > MAX_WINDOW {
        return Err(ProtocolError::Frame("reply shape"));
    }
    let count = seq * LABEL_COUNT;
    if logits.len() != count {
        return Err(ProtocolError::Frame("reply length"));
    }
    if !logits.iter().all(|value| value.is_finite()) {
        return Err(ProtocolError::Frame("reply float"));
    }
    let mut payload = Vec::with_capacity(8 + 4 * count);
    payload.extend_from_slice(&1u16.to_le_bytes());
    payload.extend_from_slice(&(seq as u16).to_le_bytes());
    payload.extend_from_slice(&(count as u32).to_le_bytes());
    for value in logits {
        payload.extend_from_slice(&value.to_le_bytes());
    }
    Ok(encode_frame(KIND_LOGITS, id, &payload))
}

/// Encodes the one recoverable error frame. It refuses this request only; the
/// helper keeps serving.
pub fn encode_error(id: u64, code: u16) -> Vec<u8> {
    encode_frame(KIND_ERROR, id, &code.to_le_bytes())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    const LOGITS_LIMIT: FrameLimit = FrameLimit {
        kind: KIND_LOGITS,
        min_payload: 8,
        max_payload: 8 + 4 * MAX_WINDOW * LABEL_COUNT,
        id_nonzero: false,
    };
    const ERROR_LIMIT: FrameLimit = FrameLimit {
        kind: KIND_ERROR,
        min_payload: 2,
        max_payload: 2,
        id_nonzero: false,
    };

    fn request_frame(id: u64, ids: &[u32]) -> Vec<u8> {
        let mut payload = Vec::new();
        payload.extend_from_slice(&1u16.to_le_bytes());
        payload.extend_from_slice(&(ids.len() as u16).to_le_bytes());
        for id in ids {
            payload.extend_from_slice(&id.to_le_bytes());
        }
        encode_frame(KIND_REQUEST, id, &payload)
    }

    fn header(version: u16, kind: u16, length: u32, id: u64) -> Vec<u8> {
        let mut out = Vec::new();
        out.extend_from_slice(&version.to_le_bytes());
        out.extend_from_slice(&kind.to_le_bytes());
        out.extend_from_slice(&length.to_le_bytes());
        out.extend_from_slice(&id.to_le_bytes());
        out
    }

    #[test]
    fn hello_has_fixed_bio_order() {
        let payload = hello_payload();
        assert!(payload.len() > 2);
        let mut offset = 2;
        for label in LABELS {
            let length = u16::from_le_bytes([payload[offset], payload[offset + 1]]) as usize;
            offset += 2;
            assert_eq!(&payload[offset..offset + length], label.as_bytes());
            offset += length;
        }
        assert_eq!(offset, payload.len());
        assert_eq!(
            payload[0] as usize | ((payload[1] as usize) << 8),
            LABEL_COUNT
        );
    }

    #[test]
    fn request_round_trips_through_frame() {
        let encoded = request_frame(9, &[0, 5, 6, 2]);
        assert_eq!(&encoded[0..2], &VERSION.to_le_bytes());
        assert_eq!(&encoded[2..4], &KIND_REQUEST.to_le_bytes());
        assert_eq!(&encoded[4..8], &20u32.to_le_bytes());
        assert_eq!(&encoded[8..16], &9u64.to_le_bytes());
        let mut cursor = Cursor::new(encoded);
        let frame = read_frame(&mut cursor, REQUEST_LIMIT).unwrap().unwrap();
        assert_eq!(frame.id, 9);
        let (seq, ids) = decode_request(&frame.payload).unwrap();
        assert_eq!(seq, 4);
        assert_eq!(ids, vec![0, 5, 6, 2]);
    }

    /// Returns the fixed header once, then fails every later read, proving a
    /// header-only rejection happened before any body read.
    struct HeaderOnly {
        header: Vec<u8>,
        offset: usize,
    }

    impl Read for HeaderOnly {
        fn read(&mut self, buffer: &mut [u8]) -> io::Result<usize> {
            if self.offset >= self.header.len() {
                return Err(io::Error::other("body read"));
            }
            let count = std::cmp::min(buffer.len(), self.header.len() - self.offset);
            buffer[..count].copy_from_slice(&self.header[self.offset..self.offset + count]);
            self.offset += count;
            Ok(count)
        }
    }

    #[test]
    fn read_frame_rejects_bad_headers_and_truncation() {
        let invalid_headers = [
            header(VERSION + 1, KIND_REQUEST, 8, 1),
            header(VERSION, KIND_HELLO, 8, 1),
            header(VERSION, KIND_REQUEST, 8, 0),
            header(VERSION, KIND_REQUEST, 0, 1),
            header(VERSION, KIND_REQUEST, 3, 1),
            header(VERSION, KIND_REQUEST, (4 + 4 * MAX_WINDOW + 1) as u32, 1),
            header(VERSION, KIND_REQUEST, MAX_PAYLOAD as u32 + 1, 1),
        ];
        for raw in invalid_headers {
            let mut source = HeaderOnly {
                header: raw,
                offset: 0,
            };
            assert!(matches!(
                read_frame(&mut source, REQUEST_LIMIT),
                Err(ProtocolError::Frame(_))
            ));
        }
        // A valid header whose body is truncated must not be accepted.
        let mut truncated = header(VERSION, KIND_REQUEST, 8, 1);
        truncated.extend_from_slice(&[1, 2]);
        assert!(read_frame(&mut Cursor::new(truncated), REQUEST_LIMIT).is_err());
        let mut header_short = header(VERSION, KIND_REQUEST, 8, 1);
        header_short.truncate(HEADER_SIZE - 1);
        assert!(read_frame(&mut Cursor::new(header_short), REQUEST_LIMIT).is_err());
        assert!(read_frame(&mut Cursor::new(Vec::new()), REQUEST_LIMIT)
            .unwrap()
            .is_none());
    }

    #[test]
    fn request_rejects_impossible_sizes_before_body() {
        let mut smallest = Cursor::new(request_frame(1, &[0]));
        assert!(read_frame(&mut smallest, REQUEST_LIMIT).unwrap().is_some());
        for length in [4, 9] {
            let mut source = HeaderOnly {
                header: header(VERSION, KIND_REQUEST, length, 1),
                offset: 0,
            };
            let result = read_frame(&mut source, REQUEST_LIMIT);
            assert!(
                matches!(result, Err(ProtocolError::Frame("length"))),
                "declared length {length}: {result:?}"
            );
        }
    }

    #[test]
    fn decode_request_rejects_bad_shape_length_and_ids() {
        let payload = |rows: u16, seq: u16, ids: &[u32]| {
            let mut out = Vec::new();
            out.extend_from_slice(&rows.to_le_bytes());
            out.extend_from_slice(&seq.to_le_bytes());
            for id in ids {
                out.extend_from_slice(&id.to_le_bytes());
            }
            out
        };
        assert!(decode_request(&payload(1, 1, &[0])).is_ok());
        assert!(decode_request(&payload(2, 1, &[0])).is_err());
        assert!(decode_request(&payload(1, 0, &[])).is_err());
        assert!(decode_request(&payload(1, (MAX_WINDOW + 1) as u16, &[])).is_err());
        assert!(decode_request(&payload(1, 2, &[0])).is_err());
        assert!(decode_request(&payload(1, 1, &[VOCAB])).is_err());
        assert!(decode_request(&payload(1, 1, &[0, 1])).is_err());
        assert!(decode_request(&[1, 0]).is_err());
        assert_eq!(
            decode_request(&payload(1, 2, &[0, 2])).unwrap(),
            (2, vec![0, 2])
        );
    }

    #[test]
    fn encode_logits_rejects_bad_shape_length_and_floats() {
        assert!(encode_logits(1, 1, &[0.0; LABEL_COUNT]).is_ok());
        assert!(encode_logits(1, 1, &[0.0; LABEL_COUNT - 1]).is_err());
        assert!(encode_logits(1, 0, &[]).is_err());
        assert!(encode_logits(1, (MAX_WINDOW + 1) as u16, &[]).is_err());
        let mut values = vec![0.0; LABEL_COUNT];
        values[3] = f32::NAN;
        assert!(encode_logits(1, 1, &values).is_err());
        values[3] = f32::INFINITY;
        assert!(encode_logits(1, 1, &values).is_err());
    }

    #[test]
    fn reply_and_error_echo_the_request_id() {
        let logits = encode_logits(42, 1, &[0.5; LABEL_COUNT]).unwrap();
        let mut cursor = Cursor::new(logits);
        let frame = read_frame(&mut cursor, LOGITS_LIMIT).unwrap().unwrap();
        assert_eq!(frame.id, 42);
        assert_eq!(&frame.payload[0..2], &1u16.to_le_bytes());
        assert_eq!(&frame.payload[2..4], &1u16.to_le_bytes());
        assert_eq!(&frame.payload[4..8], &(LABEL_COUNT as u32).to_le_bytes());
        assert_eq!(frame.payload.len(), 8 + 4 * LABEL_COUNT);
        let error = encode_error(42, REFUSAL_BAD_REQUEST);
        let mut cursor = Cursor::new(error);
        let frame = read_frame(&mut cursor, ERROR_LIMIT).unwrap().unwrap();
        assert_eq!(frame.id, 42);
        assert_eq!(frame.payload, REFUSAL_BAD_REQUEST.to_le_bytes());
    }
}
