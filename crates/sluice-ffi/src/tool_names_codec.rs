// SPDX-License-Identifier: Apache-2.0
//! Fixed little-endian alias table shared by the conversation request and
//! response encode additive exports.
//!
//! One table is an attempt-local snapshot of the reversible flattening the Rust
//! request conversion performed for namespaced Responses tools. The format is
//! deliberately independent of both the decision ABI and every codec envelope:
//! the caller passes it only on the additive symbols that opted in.
//!
//! Layout:
//!   u32 entry count
//!   for each entry: u32 alias length, alias bytes,
//!                   u32 namespace length, namespace bytes,
//!                   u32 name length, name bytes
//! All integers are little-endian and every string is UTF-8.

use crate::{bytes, STATUS_INVALID_ARGUMENT, STATUS_TOO_LARGE};
use sluice_protocol::tool_names::ToolNameMap;

/// Aggregate alias-table bound. One entry is three names plus their lengths;
/// this is far above every request's tool list.
pub const TOOL_NAMES_MAX_BYTES: usize = 1 << 20;

/// Exact entry-count bound. The count is carried explicitly so the Rust path
/// never infers a table length from trailing bytes.
pub const TOOL_NAMES_MAX_ENTRIES: usize = 65536;

/// Serialize one immutable attempt map. The exact count leads the table.
pub fn encode(map: &ToolNameMap) -> Result<Vec<u8>, u32> {
    if map.len() > TOOL_NAMES_MAX_ENTRIES {
        return Err(STATUS_TOO_LARGE);
    }
    let mut out = Vec::with_capacity(4 + map.len() * 32);
    out.extend_from_slice(&(map.len() as u32).to_le_bytes());
    for (alias, namespace, name) in map.iter() {
        for value in [alias, namespace, name] {
            let len = u32::try_from(value.len()).map_err(|_| STATUS_TOO_LARGE)?;
            out.extend_from_slice(&len.to_le_bytes());
            out.extend_from_slice(value.as_bytes());
        }
        if out.len() > TOOL_NAMES_MAX_BYTES {
            return Err(STATUS_TOO_LARGE);
        }
    }
    Ok(out)
}

/// Parse one alias table. The count must match exactly; a truncated table, a
/// duplicate alias or a pair that `insert` refuses is invalid rather than
/// silently dropped.
pub fn decode(map: &mut ToolNameMap, raw: &[u8]) -> Result<(), u32> {
    if raw.len() > TOOL_NAMES_MAX_BYTES {
        return Err(STATUS_TOO_LARGE);
    }
    if raw.len() < 4 {
        return Err(STATUS_INVALID_ARGUMENT);
    }
    let mut cursor = 0usize;
    let count = read_u32(raw, &mut cursor)? as usize;
    if count > TOOL_NAMES_MAX_ENTRIES {
        return Err(STATUS_TOO_LARGE);
    }
    for _ in 0..count {
        let alias = read_string(raw, &mut cursor)?;
        let namespace = read_string(raw, &mut cursor)?;
        let name = read_string(raw, &mut cursor)?;
        if !map.insert(alias, namespace, name) {
            return Err(STATUS_INVALID_ARGUMENT);
        }
    }
    if cursor != raw.len() {
        return Err(STATUS_INVALID_ARGUMENT);
    }
    Ok(())
}

fn read_u32(raw: &[u8], cursor: &mut usize) -> Result<u32, u32> {
    let end = cursor.checked_add(4).ok_or(STATUS_INVALID_ARGUMENT)?;
    let slice = raw.get(*cursor..end).ok_or(STATUS_INVALID_ARGUMENT)?;
    *cursor = end;
    Ok(u32::from_le_bytes(
        slice.try_into().map_err(|_| STATUS_INVALID_ARGUMENT)?,
    ))
}

fn read_string(raw: &[u8], cursor: &mut usize) -> Result<String, u32> {
    let len = read_u32(raw, cursor)? as usize;
    let end = cursor.checked_add(len).ok_or(STATUS_INVALID_ARGUMENT)?;
    let slice = raw.get(*cursor..end).ok_or(STATUS_INVALID_ARGUMENT)?;
    *cursor = end;
    let value = std::str::from_utf8(slice).map_err(|_| STATUS_INVALID_ARGUMENT)?;
    Ok(value.to_string())
}

/// Copy one borrowed alias table into an owned `ToolNameMap`. The caller keeps
/// the source bytes alive only for this call.
///
/// # Safety
/// `address`/`len` must describe a readable range for this call.
pub unsafe fn copy_from_borrowed(address: usize, len: usize) -> Result<ToolNameMap, u32> {
    if len == 0 {
        return Ok(ToolNameMap::default());
    }
    if len > TOOL_NAMES_MAX_BYTES {
        return Err(STATUS_TOO_LARGE);
    }
    let mut map = ToolNameMap::default();
    let raw = unsafe { bytes(address, len) };
    decode(&mut map, raw)?;
    Ok(map)
}
