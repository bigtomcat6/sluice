// SPDX-License-Identifier: Apache-2.0
//! Reversible flattening of namespaced function tools, Responses custom tools
//! and long ordinary Messages tool names.
//!
//! A Responses request may declare a namespace tool whose nested functions are
//! addressed by a separate `namespace` member on a function call or choice.
//! Chat and Messages have one flat function name, so those functions are
//! exposed under a deterministic alias. A Responses custom tool also has one
//! Chat function declaration; its flat name is the original custom tool name,
//! and a response must spell the call back as `custom_tool_call` rather than a
//! function call. A Messages ordinary tool name longer than the 64-byte flat
//! target vocabulary (65–128 valid ASCII name bytes) is shortened the same
//! way, with an empty namespace record. The map below is the only authority
//! for the reverse direction: a response path must restore the exact source
//! pair and kind before it returns a call to the client.

use std::collections::{BTreeMap, BTreeSet};

use sha2::{Digest, Sha256};

/// A namespace-qualified function or custom name, as declared by a Responses
/// namespace tool, custom tool or carried on a replayed call.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ToolName {
    pub namespace: String,
    pub name: String,
    /// True for a Responses custom tool. A custom namespace child keeps its
    /// namespace and the original child name; a top-level custom tool has an
    /// empty namespace.
    pub custom: bool,
}

impl ToolName {
    pub fn new(namespace: impl Into<String>, name: impl Into<String>) -> Self {
        Self {
            namespace: namespace.into(),
            name: name.into(),
            custom: false,
        }
    }

    pub fn custom(namespace: impl Into<String>, name: impl Into<String>) -> Self {
        Self {
            namespace: namespace.into(),
            name: name.into(),
            custom: true,
        }
    }
}

/// One immutable attempt-local alias table.
///
/// The map is built while decoding one request and is returned with the
/// converted request. It is never shared across attempts or mutated after the
/// request is encoded.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ToolNameMap {
    /// Alias to the original `(namespace, name)` pair.
    by_alias: BTreeMap<String, (String, String)>,
    /// Original `(namespace, name)` pair to its alias.
    by_name: BTreeMap<String, BTreeMap<String, String>>,
    /// Aliases that name a Responses custom tool rather than a function.
    custom: BTreeSet<String>,
}

impl ToolNameMap {
    /// Add one namespaced function, or one plain flat alias with an empty
    /// namespace. Returns `false` and leaves the map unchanged when the alias
    /// or the original pair already exists.
    pub fn insert(&mut self, alias: String, namespace: String, name: String) -> bool {
        self.insert_entry(alias, namespace, name, false)
    }

    /// Add one Responses custom tool. A top-level custom tool has an empty
    /// namespace; a namespace custom child keeps its namespace. Returns
    /// `false` and leaves the map unchanged on a duplicate.
    pub fn insert_custom(&mut self, alias: String, namespace: String, name: String) -> bool {
        self.insert_entry(alias, namespace, name, true)
    }

    fn insert_entry(
        &mut self,
        alias: String,
        namespace: String,
        name: String,
        custom: bool,
    ) -> bool {
        if alias.is_empty() || name.is_empty() {
            return false;
        }
        if self.by_alias.contains_key(&alias) {
            return false;
        }
        let Some(names) = self.by_name.get(&namespace) else {
            self.by_alias
                .insert(alias.clone(), (namespace.clone(), name.clone()));
            self.by_name
                .entry(namespace)
                .or_default()
                .insert(name, alias.clone());
            if custom {
                self.custom.insert(alias);
            }
            return true;
        };
        if names.contains_key(&name) {
            return false;
        }
        self.by_alias
            .insert(alias.clone(), (namespace.clone(), name.clone()));
        self.by_name
            .entry(namespace)
            .or_default()
            .insert(name, alias.clone());
        if custom {
            self.custom.insert(alias);
        }
        true
    }

    /// Restore one alias to its original namespace and function or custom
    /// name. Custom and function entries share the same flat alias authority;
    /// [`Self::is_custom`] distinguishes the response item kind.
    pub fn restore(&self, alias: &str) -> Option<(&str, &str)> {
        self.by_alias
            .get(alias)
            .map(|(namespace, name)| (namespace.as_str(), name.as_str()))
    }

    /// Whether one alias names a Responses custom tool.
    pub fn is_custom(&self, alias: &str) -> bool {
        self.custom.contains(alias)
    }

    /// Restore one alias only when it names a Responses custom tool.
    pub fn restore_custom(&self, alias: &str) -> Option<(&str, &str)> {
        self.is_custom(alias).then(|| self.restore(alias)).flatten()
    }

    /// Restore one plain flat alias only when it names an ordinary tool with
    /// no namespace. Namespaced and Responses custom records are not returned.
    pub fn restore_plain(&self, alias: &str) -> Option<&str> {
        let (namespace, name) = self.by_alias.get(alias)?;
        (namespace.is_empty() && !self.custom.contains(alias)).then_some(name.as_str())
    }

    /// The alias for one original namespace and function or custom name.
    pub fn alias(&self, namespace: &str, name: &str) -> Option<&str> {
        self.by_name
            .get(namespace)
            .and_then(|names| names.get(name))
            .map(String::as_str)
    }

    pub fn is_empty(&self) -> bool {
        self.by_alias.is_empty()
    }

    pub fn len(&self) -> usize {
        self.by_alias.len()
    }

    /// Iterate aliases in sorted order as `(alias, namespace, name)`.
    pub fn iter(&self) -> impl Iterator<Item = (&str, &str, &str)> {
        self.by_alias
            .iter()
            .map(|(alias, (namespace, name))| (alias.as_str(), namespace.as_str(), name.as_str()))
    }
}

/// The deterministic flat spelling for a namespaced function. Both components
/// must already be valid target function names.
///
/// A joined `namespace + "__" + name` of at most 64 bytes is returned
/// unchanged. Longer names keep the same 64-byte alias bound:
///
/// - the first 46 bytes of the ASCII `namespace + "__" + name` joined spelling,
/// - then `"__"`,
/// - then the first 16 lowercase hex digits of SHA-256 over the ASCII bytes
///   `namespace + NUL + name`.
///
/// The Go protocol mirrors this format byte for byte so request admission and
/// this reversible map agree on every alias.
pub fn flatten_tool_name(namespace: &str, name: &str) -> Option<String> {
    if !valid_component(namespace) || !valid_component(name) {
        return None;
    }
    if namespace.len() + 2 + name.len() <= 64 {
        let mut alias = String::with_capacity(namespace.len() + name.len() + 2);
        alias.push_str(namespace);
        alias.push_str("__");
        alias.push_str(name);
        return valid_alias(&alias).then_some(alias);
    }
    let joined = namespace
        .as_bytes()
        .iter()
        .chain(b"__")
        .chain(name.as_bytes());
    Some(shortened_alias(joined.copied(), namespace, name))
}

/// Whether one ordinary Messages tool name exceeds the 64-byte flat target
/// vocabulary and is a valid ASCII function name within the admitted 128-byte
/// source bound. Every other name is left unchanged.
pub fn plain_tool_name_needs_alias(name: &str) -> bool {
    (65..=128).contains(&name.len()) && name.bytes().all(valid_alias_byte)
}

/// The deterministic flat spelling for one long ordinary Messages tool name.
/// Returns `None` for names that are not shortened (64 bytes or fewer, longer
/// than 128 bytes, or not an ASCII `[A-Za-z0-9_-]` name).
///
/// A shortened name is the first 46 bytes of the original followed by `"__"`
/// and the first 16 lowercase hex digits of SHA-256 over the bytes
/// `NUL + name` (the same framing as a namespace alias with an empty
/// namespace).
pub fn shorten_plain_tool_name(name: &str) -> Option<String> {
    plain_tool_name_needs_alias(name).then(|| shortened_alias(name.bytes(), "", name))
}

fn shortened_alias(prefix: impl Iterator<Item = u8>, namespace: &str, name: &str) -> String {
    let mut alias = String::with_capacity(64);
    for byte in prefix.take(46) {
        debug_assert!(byte.is_ascii());
        alias.push(byte as char);
    }
    alias.push_str("__");
    let mut digest = Sha256::new();
    digest.update(namespace.as_bytes());
    digest.update([0u8]);
    digest.update(name.as_bytes());
    const HEX: &[u8; 16] = b"0123456789abcdef";
    for &byte in &digest.finalize()[..8] {
        alias.push(HEX[usize::from(byte >> 4)] as char);
        alias.push(HEX[usize::from(byte & 0x0f)] as char);
    }
    debug_assert_eq!(alias.len(), 64);
    debug_assert!(valid_alias(&alias));
    alias
}

/// Whether `name` is a plausible flat function name for every conversation
/// target this crate writes. Components are checked with the same bound.
pub fn valid_tool_name(name: &str) -> bool {
    valid_alias(name)
}

fn valid_component(component: &str) -> bool {
    !component.is_empty() && valid_alias(component)
}

fn valid_alias(alias: &str) -> bool {
    !alias.is_empty() && alias.len() <= 64 && alias.bytes().all(valid_alias_byte)
}

fn valid_alias_byte(byte: u8) -> bool {
    byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-'
}
