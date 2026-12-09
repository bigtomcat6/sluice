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
//! The high bit of the alias length is the custom-tool flag (0 = function,
//! 1 = Responses custom tool); the remaining bits are the alias byte length.
//! All other length words keep the high bit clear. A custom-free table is
//! byte-identical to the legacy format because it carries no extra word. A
//! custom top-level tool carries an empty namespace; a namespace custom child
//! carries its namespace.

use crate::{bytes, STATUS_INVALID_ARGUMENT, STATUS_TOO_LARGE};
use sluice_protocol::tool_names::ToolNameMap;

/// Reserved high bit in the alias length word for a Responses custom tool.
const CUSTOM_ALIAS_FLAG: u32 = 1 << 31;
/// Alias and member lengths must stay below the reserved flag bit.
const MAX_LENGTH: u32 = CUSTOM_ALIAS_FLAG - 1;

/// Aggregate alias-table bound. One entry is three names and their lengths;
/// the custom flag occupies a reserved bit of the alias length, so a
/// custom-free table keeps its former byte size.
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
        let alias_len = u32::try_from(alias.len()).map_err(|_| STATUS_TOO_LARGE)?;
        if alias_len > MAX_LENGTH {
            return Err(STATUS_TOO_LARGE);
        }
        let alias_len = if map.is_custom(alias) {
            alias_len | CUSTOM_ALIAS_FLAG
        } else {
            alias_len
        };
        out.extend_from_slice(&alias_len.to_le_bytes());
        out.extend_from_slice(alias.as_bytes());
        for value in [namespace, name] {
            let len = u32::try_from(value.len()).map_err(|_| STATUS_TOO_LARGE)?;
            if len > MAX_LENGTH {
                return Err(STATUS_TOO_LARGE);
            }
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
        let alias_raw = read_u32(raw, &mut cursor)?;
        let custom = alias_raw & CUSTOM_ALIAS_FLAG != 0;
        let alias_len = alias_raw & !CUSTOM_ALIAS_FLAG;
        let alias = read_string_len(raw, &mut cursor, alias_len)?;
        let namespace = read_string(raw, &mut cursor)?;
        let name = read_string(raw, &mut cursor)?;
        let inserted = if custom {
            map.insert_custom(alias, namespace, name)
        } else if !namespace.is_empty() {
            map.insert(alias, namespace, name)
        } else {
            false
        };
        if !inserted {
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
    let len = read_u32(raw, cursor)?;
    if len & CUSTOM_ALIAS_FLAG != 0 {
        return Err(STATUS_INVALID_ARGUMENT);
    }
    read_string_len(raw, cursor, len)
}

fn read_string_len(raw: &[u8], cursor: &mut usize, len: u32) -> Result<String, u32> {
    let len = len as usize;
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

#[cfg(test)]
mod tests {
    use super::*;

    fn legacy_table(entries: &[(&str, &str, &str)]) -> Vec<u8> {
        let mut out = Vec::new();
        out.extend_from_slice(&(entries.len() as u32).to_le_bytes());
        for (alias, namespace, name) in entries {
            for value in [alias, namespace, name] {
                out.extend_from_slice(&(value.len() as u32).to_le_bytes());
                out.extend_from_slice(value.as_bytes());
            }
        }
        out
    }

    #[test]
    fn custom_free_table_keeps_legacy_bytes() {
        let mut map = ToolNameMap::default();
        assert!(map.insert(
            "synthetic_namespace__lookup".into(),
            "synthetic_namespace".into(),
            "lookup".into()
        ));
        let raw = encode(&map).expect("legacy table encodes");
        assert_eq!(
            raw,
            legacy_table(&[(
                "synthetic_namespace__lookup",
                "synthetic_namespace",
                "lookup"
            )])
        );
        let mut decoded = ToolNameMap::default();
        decode(&mut decoded, &raw).expect("legacy table decodes");
        assert_eq!(decoded, map);
    }

    #[test]
    fn formerly_valid_alias_table_at_the_byte_bound_still_encodes() {
        let namespace = "n".repeat(64);
        let mut map = ToolNameMap::default();
        for index in 0..5100u32 {
            assert!(map.insert(
                format!("{index:064}"),
                namespace.clone(),
                format!("{:064}", index + 10_000)
            ));
        }
        let legacy_len = 4 + map.len() * (12 + 64 * 3);
        assert!(legacy_len < TOOL_NAMES_MAX_BYTES);
        let raw = encode(&map).expect("formerly valid alias table encodes");
        assert_eq!(raw.len(), legacy_len);
        let mut decoded = ToolNameMap::default();
        decode(&mut decoded, &raw).expect("legacy table decodes");
        assert_eq!(decoded.len(), map.len());
    }

    #[test]
    fn reserved_flag_on_a_non_alias_length_is_rejected() {
        let mut raw = legacy_table(&[("alias", "ns", "name")]);
        let namespace_length = 4 + 4 + "alias".len();
        let broken = u32::from_le_bytes(
            raw[namespace_length..namespace_length + 4]
                .try_into()
                .unwrap(),
        ) | CUSTOM_ALIAS_FLAG;
        raw[namespace_length..namespace_length + 4].copy_from_slice(&broken.to_le_bytes());
        let mut decoded = ToolNameMap::default();
        assert_eq!(decode(&mut decoded, &raw), Err(STATUS_INVALID_ARGUMENT));
    }

    #[test]
    fn mixed_custom_table_round_trips_in_the_same_payload_size() {
        let mut map = ToolNameMap::default();
        assert!(map.insert(
            "synthetic_namespace__lookup".into(),
            "synthetic_namespace".into(),
            "lookup".into()
        ));
        assert!(map.insert_custom(
            "synthetic_custom".into(),
            String::new(),
            "synthetic_custom".into()
        ));
        let raw = encode(&map).expect("mixed table encodes");
        assert_eq!(
            raw.len(),
            legacy_table(&[
                (
                    "synthetic_namespace__lookup",
                    "synthetic_namespace",
                    "lookup"
                ),
                ("synthetic_custom", "", "synthetic_custom"),
            ])
            .len()
        );
        let mut decoded = ToolNameMap::default();
        decode(&mut decoded, &raw).expect("mixed table decodes");
        assert_eq!(decoded, map);
        assert!(decoded.restore_custom("synthetic_custom").is_some());
    }
}
