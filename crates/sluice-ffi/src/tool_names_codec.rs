// SPDX-License-Identifier: Apache-2.0
//! Fixed little-endian alias table shared by the conversation request and
//! response encode additive exports.
//!
//! One table is an attempt-local snapshot of the reversible flattening the Rust
//! request conversion performed for namespaced Responses tools, custom tools
//! and plain long-name aliases. The format is deliberately independent of both
//! the decision ABI and every codec envelope: the caller passes it only on the
//! additive symbols that opted in.
//!
//! Layout:
//!   u32 entry count
//!   for each entry: u32 alias length, alias bytes,
//!                   u32 namespace length, namespace bytes,
//!                   u32 name length, name bytes
//! The high bit of the alias length is the custom-tool flag (0 = ordinary,
//! 1 = Responses custom tool); the remaining bits are the alias byte length.
//! All other length words keep the high bit clear. Every entry uses the same
//! three length-prefixed strings as the legacy format, so a namespaced-function
//! table keeps its former bytes. An ordinary entry with a non-empty namespace
//! is a namespaced function alias. An ordinary entry with an empty namespace is
//! a plain flat alias for a name that had no namespace. A custom top-level tool
//! carries an empty namespace; a namespace custom child carries its namespace.
//! Older Rust and Go decoders rejected the plain ordinary record (empty
//! namespace with the custom bit clear). A mixed-version Core rejects it until
//! both the linked Rust static library and the Go Core are rebuilt from the
//! same source; the C layout, symbols and ABI version do not change.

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
        // The map owns entry validation and uniqueness. Ordinary entries may
        // carry a namespace (namespaced function) or an empty namespace (plain
        // flat alias); the custom bit alone distinguishes a Responses custom
        // tool. Empty alias/original names and duplicate entries are rejected
        // by the map insertion.
        let inserted = if custom {
            map.insert_custom(alias, namespace, name)
        } else {
            map.insert(alias, namespace, name)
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

    fn flagged_table(entries: &[(&str, bool, &str, &str)]) -> Vec<u8> {
        let mut out = Vec::new();
        out.extend_from_slice(&(entries.len() as u32).to_le_bytes());
        for (alias, custom, namespace, name) in entries {
            let alias_len = alias.len() as u32 | if *custom { CUSTOM_ALIAS_FLAG } else { 0 };
            out.extend_from_slice(&alias_len.to_le_bytes());
            out.extend_from_slice(alias.as_bytes());
            for value in [namespace, name] {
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
        let base = legacy_table(&[("alias", "ns", "name")]);
        let namespace_length = 4 + 4 + "alias".len();
        let name_length = namespace_length + 4 + "ns".len();
        for offset in [namespace_length, name_length] {
            let mut raw = base.clone();
            let broken =
                u32::from_le_bytes(raw[offset..offset + 4].try_into().unwrap()) | CUSTOM_ALIAS_FLAG;
            raw[offset..offset + 4].copy_from_slice(&broken.to_le_bytes());
            let mut decoded = ToolNameMap::default();
            assert_eq!(decode(&mut decoded, &raw), Err(STATUS_INVALID_ARGUMENT));
        }
    }

    #[test]
    fn plain_ordinary_entry_with_empty_namespace_round_trips() {
        let alias = "synthetic_plain_alias";
        let name = "synthetic_plain_original_name";
        let mut map = ToolNameMap::default();
        assert!(map.insert(alias.into(), String::new(), name.into()));
        let raw = encode(&map).expect("plain table encodes");
        assert_eq!(raw, legacy_table(&[(alias, "", name)]));
        let mut decoded = ToolNameMap::default();
        decode(&mut decoded, &raw).expect("plain table decodes");
        assert_eq!(decoded, map);
        assert_eq!(decoded.restore(alias), Some(("", name)));
        assert!(!decoded.is_custom(alias));
        assert_eq!(decoded.restore_custom(alias), None);
        assert_eq!(decoded.alias("", name), Some(alias));
    }

    #[test]
    fn plain_record_bytes_and_decode_match_the_go_codec() {
        let raw = vec![
            1, 0, 0, 0, // entry count
            1, 0, 0, 0, b'a', // alias length and bytes, custom bit clear
            0, 0, 0, 0, // empty namespace length
            8, 0, 0, 0, b'o', b'r', b'i', b'g', b'i', b'n', b'a', b'l',
        ];
        let mut decoded = ToolNameMap::default();
        decode(&mut decoded, &raw).expect("plain record layout decodes");
        assert_eq!(decoded.restore("a"), Some(("", "original")));
        let mut map = ToolNameMap::default();
        assert!(map.insert("a".into(), String::new(), "original".into()));
        assert_eq!(encode(&map).expect("plain record encodes"), raw);
    }

    #[test]
    fn plain_and_custom_top_level_entries_differ_only_by_the_custom_bit() {
        let alias = "synthetic_alias";
        let name = "synthetic_original";
        let plain = flagged_table(&[(alias, false, "", name)]);
        let custom = flagged_table(&[(alias, true, "", name)]);
        assert_eq!(plain.len(), custom.len());
        let plain_len = u32::from_le_bytes(plain[4..8].try_into().unwrap());
        let custom_len = u32::from_le_bytes(custom[4..8].try_into().unwrap());
        assert_eq!(plain_len ^ custom_len, CUSTOM_ALIAS_FLAG);

        let mut plain_map = ToolNameMap::default();
        decode(&mut plain_map, &plain).expect("plain entry decodes");
        assert!(!plain_map.is_custom(alias));
        assert_eq!(plain_map.restore(alias), Some(("", name)));
        assert_eq!(plain_map.restore_custom(alias), None);

        let mut custom_map = ToolNameMap::default();
        decode(&mut custom_map, &custom).expect("custom entry decodes");
        assert!(custom_map.is_custom(alias));
        assert_eq!(custom_map.restore(alias), Some(("", name)));
        assert_eq!(custom_map.restore_custom(alias), Some(("", name)));
    }

    #[test]
    fn namespace_custom_entry_keeps_its_flag_namespace_and_legacy_size() {
        let alias = "synthetic_namespace__custom";
        let namespace = "synthetic_namespace";
        let name = "custom";
        let mut map = ToolNameMap::default();
        assert!(map.insert_custom(alias.into(), namespace.into(), name.into()));
        let raw = encode(&map).expect("namespace custom table encodes");
        assert_eq!(raw, flagged_table(&[(alias, true, namespace, name)]));
        let mut decoded = ToolNameMap::default();
        decode(&mut decoded, &raw).expect("namespace custom table decodes");
        assert_eq!(decoded, map);
        assert_eq!(decoded.restore_custom(alias), Some((namespace, name)));
    }

    #[test]
    fn empty_alias_or_original_name_is_rejected() {
        for raw in [
            flagged_table(&[("", false, "ns", "name")]),
            flagged_table(&[("alias", false, "ns", "")]),
            flagged_table(&[("", true, "", "name")]),
            flagged_table(&[("alias", true, "", "")]),
        ] {
            let mut decoded = ToolNameMap::default();
            assert_eq!(decode(&mut decoded, &raw), Err(STATUS_INVALID_ARGUMENT));
        }
    }

    #[test]
    fn duplicate_alias_or_original_pair_is_rejected() {
        for raw in [
            flagged_table(&[
                ("alias", false, "ns1", "name1"),
                ("alias", false, "ns2", "name2"),
            ]),
            flagged_table(&[("a1", false, "ns", "same"), ("a2", false, "ns", "same")]),
            flagged_table(&[("a1", false, "", "original"), ("a2", false, "", "original")]),
            flagged_table(&[("a1", false, "", "original"), ("a2", true, "", "original")]),
        ] {
            let mut decoded = ToolNameMap::default();
            assert_eq!(decode(&mut decoded, &raw), Err(STATUS_INVALID_ARGUMENT));
        }
    }

    #[test]
    fn truncated_and_trailing_tables_are_rejected() {
        let raw = legacy_table(&[("alias", "ns", "name")]);
        let mut decoded = ToolNameMap::default();
        assert_eq!(
            decode(&mut decoded, &raw[..raw.len() - 1]),
            Err(STATUS_INVALID_ARGUMENT)
        );
        let mut trailing = raw.clone();
        trailing.push(0);
        let mut decoded = ToolNameMap::default();
        assert_eq!(
            decode(&mut decoded, &trailing),
            Err(STATUS_INVALID_ARGUMENT)
        );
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
