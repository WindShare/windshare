use std::{borrow::Cow, fmt::Write as _};

const fn is_unsafe_display_char(ch: char) -> bool {
    // Control chars, Unicode line/paragraph separators (U+2028..=U+2029), and
    // BiDi formatting controls can break card wrapping or reorder trailing labels.
    ch.is_control()
        || matches!(
            ch,
            '\u{061C}' | '\u{200E}'..='\u{200F}' | '\u{2028}'..='\u{202E}' | '\u{2066}'..='\u{2069}'
        )
}

/// Unicode 15 format characters rejected by `core/catalog.CanonicalName`
/// (excluding textual joiners `U+200C`/`U+200D` and soft hyphen `U+00AD`).
/// Kept scoped to invalid-catalog-name and omission displays so general UI text
/// (such as local save folders with emoji subdivision flag tags `U+E0020..=U+E007F`)
/// stays intact. Parity with `core/testvectors/path-policy.json` is unit-tested.
pub(super) const fn is_catalog_rejected_format_char(ch: char) -> bool {
    matches!(
        ch,
        '\u{0600}'..='\u{0605}'
            | '\u{061C}'
            | '\u{06DD}'
            | '\u{070F}'
            | '\u{0890}'..='\u{0891}'
            | '\u{08E2}'
            | '\u{180E}'
            | '\u{200B}'
            | '\u{200E}'..='\u{200F}'
            | '\u{202A}'..='\u{202E}'
            | '\u{2060}'..='\u{2064}'
            | '\u{2066}'..='\u{206F}'
            | '\u{FEFF}'
            | '\u{FFF9}'..='\u{FFFB}'
            | '\u{110BD}'
            | '\u{110CD}'
            | '\u{13430}'..='\u{1343F}'
            | '\u{1BCA0}'..='\u{1BCA3}'
            | '\u{1D173}'..='\u{1D17A}'
            | '\u{E0001}'
            | '\u{E0020}'..='\u{E007F}'
    )
}

const fn is_invalid_catalog_display_char(ch: char) -> bool {
    is_unsafe_display_char(ch) || is_catalog_rejected_format_char(ch)
}

fn sanitize_display_text_with(text: &str, should_escape: fn(char) -> bool) -> Cow<'_, str> {
    if !text.chars().any(should_escape) {
        return Cow::Borrowed(text);
    }
    let mut sanitized = String::with_capacity(text.len());
    for ch in text.chars() {
        match ch {
            '\n' => sanitized.push_str(r"\n"),
            '\r' => sanitized.push_str(r"\r"),
            '\t' => sanitized.push_str(r"\t"),
            _ if should_escape(ch) => {
                let _ = write!(sanitized, "\\u{{{:04X}}}", u32::from(ch));
            }
            _ => sanitized.push(ch),
        }
    }
    Cow::Owned(sanitized)
}

pub(super) fn sanitize_display_text(text: &str) -> Cow<'_, str> {
    sanitize_display_text_with(text, is_unsafe_display_char)
}

pub(super) fn sanitize_invalid_catalog_name(text: &str) -> Cow<'_, str> {
    sanitize_display_text_with(text, is_invalid_catalog_display_char)
}

fn is_windows_style_path(path: &str) -> bool {
    if path.starts_with(r"\\") {
        return true;
    }
    let bytes = path.as_bytes();
    bytes.len() >= 2 && bytes[0].is_ascii_alphabetic() && bytes[1] == b':'
}

// POSIX filenames may legally contain backslashes (the real-world trigger for
// `SourceInvalidName::PathSeparator`), so only treat `\` as a path separator
// for Windows-style paths or non-separator relative paths without `/`.
fn should_split_backslash(path: &str, backslash_may_be_in_name: bool) -> bool {
    if path.starts_with('/') {
        return false;
    }
    if is_windows_style_path(path) {
        return true;
    }
    !backslash_may_be_in_name && !path.contains('/')
}

fn leaf_component(path: &str, split_backslash: bool) -> Option<&str> {
    let leaf = if split_backslash {
        path.trim_end_matches(['/', '\\'])
            .rsplit(['/', '\\'])
            .next()
    } else {
        path.trim_end_matches('/').rsplit('/').next()
    };
    leaf.filter(|name| !name.is_empty() && !matches!(*name, "." | ".."))
}

pub(super) fn item_display_name(path: &str) -> Option<Cow<'_, str>> {
    leaf_component(path, should_split_backslash(path, false)).map(sanitize_display_text)
}

pub(super) fn invalid_catalog_item_display_name(
    path: &str,
    backslash_may_be_in_name: bool,
) -> Option<Cow<'_, str>> {
    leaf_component(path, should_split_backslash(path, backslash_may_be_in_name))
        .map(sanitize_invalid_catalog_name)
}

pub(super) fn filesystem_root_display_label(path: &str) -> Option<Cow<'_, str>> {
    let trimmed = path.trim();
    if trimmed.is_empty() || matches!(trimmed, "." | "..") {
        return None;
    }
    // Preserve root spelling ("/", "D:\", "\\server\share") instead of leaf
    // extraction, which strips root prefixes and separators.
    let normalized = if trimmed.chars().all(|ch| ch == '/') {
        Cow::Borrowed("/")
    } else if let Some(unc) = trimmed.strip_prefix(r"\\?\UNC\") {
        Cow::Owned(format!(r"\\{}", unc.trim_end_matches(['/', '\\'])))
    } else if let Some(extended) = trimmed.strip_prefix(r"\\?\") {
        Cow::Borrowed(extended)
    } else if trimmed.starts_with(r"\\") {
        Cow::Borrowed(trimmed.trim_end_matches(['/', '\\']))
    } else {
        Cow::Borrowed(trimmed)
    };
    if normalized.is_empty() || normalized.as_ref() == r"\\" {
        return None;
    }
    Some(match normalized {
        Cow::Borrowed(value) => sanitize_display_text(value),
        Cow::Owned(value) => Cow::Owned(sanitize_display_text(&value).into_owned()),
    })
}

fn path_segments(path: &str) -> Vec<&str> {
    let trimmed = path
        .strip_prefix(r"\\?\UNC\")
        .or_else(|| path.strip_prefix(r"\\?\"))
        .unwrap_or(path);
    trimmed
        .split(['/', '\\'])
        .filter(|segment| !segment.is_empty() && *segment != ".")
        .collect()
}

fn path_separator(path: &str) -> &'static str {
    if path.contains('\\') { "\\" } else { "/" }
}

pub(super) fn distinguishing_display_names(
    first_path: &str,
    second_path: &str,
) -> Option<(String, String)> {
    let first = path_segments(first_path);
    let second = path_segments(second_path);
    if first.is_empty() || second.is_empty() {
        return None;
    }
    // Upstream osfs already proved the leaf names collide under Unicode 15
    // folding; expand from the right only when the parent paths actually differ.
    let first_parents = &first[..first.len() - 1];
    let second_parents = &second[..second.len() - 1];
    let extra_parents = if first_parents == second_parents {
        0
    } else {
        let common_suffix = first_parents
            .iter()
            .rev()
            .zip(second_parents.iter().rev())
            .take_while(|(left, right)| left == right)
            .count();
        common_suffix + 1
    };
    let format_tail = |segments: &[&str], sep: &str| {
        let keep = (extra_parents + 1).min(segments.len());
        let joined = segments[segments.len() - keep..].join(sep);
        sanitize_display_text(&joined).into_owned()
    };
    Some((
        format_tail(&first, path_separator(first_path)),
        format_tail(&second, path_separator(second_path)),
    ))
}
