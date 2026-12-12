#[cfg(test)]
#[path = "file_url_tests.rs"]
mod tests;

/// Rejection reasons for file manager selections supplied as URLs.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SelectionUrlError {
    Empty,
    TooManyItems,
    NonLocal,
    Unresolvable,
    Malformed,
}

impl SelectionUrlError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Empty => "empty_selection",
            Self::TooManyItems => "too_many_items",
            Self::NonLocal => "non_local_item",
            Self::Unresolvable => "unresolvable_file_reference",
            Self::Malformed => "malformed_file_url",
        }
    }
}

impl std::fmt::Display for SelectionUrlError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(self.reason())
    }
}

impl std::error::Error for SelectionUrlError {}

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub fn local_file_path(raw: &str) -> Result<std::path::PathBuf, SelectionUrlError> {
    use std::{ffi::OsString, os::unix::ffi::OsStringExt, path::PathBuf};

    parse_file_url_bytes(raw).map(|bytes| PathBuf::from(OsString::from_vec(bytes)))
}

/// Decodes a local `file://` URL into raw POSIX path bytes without lossy UTF-8 conversion.
///
/// Accepts empty (`file:///...`) and `localhost` (`file://localhost/...`) authorities,
/// rejects non-`file` schemes (with or without `//`), remote hosts (with or without a
/// trailing slash), query/fragment components, unescaped controls, invalid escapes,
/// encoded separators, NUL bytes, and parent-directory (`..`) traversal segments.
/// Trailing slashes on non-root paths are trimmed to match picker and CLI selections.
///
/// # Errors
/// Returns [`SelectionUrlError::NonLocal`] for non-local schemes or hosts, or
/// [`SelectionUrlError::Malformed`] for malformed, NUL-containing, or traversal URLs.
#[cfg(any(target_os = "linux", target_os = "macos", test))]
fn parse_file_url_bytes(raw: &str) -> Result<Vec<u8>, SelectionUrlError> {
    let (scheme, after_scheme) = raw.split_once(':').ok_or(SelectionUrlError::Malformed)?;
    if !is_valid_uri_scheme(scheme) {
        return Err(SelectionUrlError::Malformed);
    }
    if !scheme.eq_ignore_ascii_case("file") {
        return Err(SelectionUrlError::NonLocal);
    }
    let rest = after_scheme
        .strip_prefix("//")
        .ok_or(SelectionUrlError::Malformed)?;
    // RFC 3986 terminates authority at the first `/`, `?`, `#`, or end of string so
    // bare remote hosts (`file://host`) classify as NonLocal without misclassifying
    // `file://?query` or `file://#frag` as having a remote host.
    let authority_end = rest.find(['/', '?', '#']).unwrap_or(rest.len());
    let authority = &rest[..authority_end];
    if !authority.is_empty() && !authority.eq_ignore_ascii_case("localhost") {
        return Err(SelectionUrlError::NonLocal);
    }
    let raw_path = &rest[authority_end..];
    if !raw_path.starts_with('/')
        || raw_path.contains(['?', '#'])
        || raw_path.bytes().any(|b| b.is_ascii_control())
    {
        return Err(SelectionUrlError::Malformed);
    }
    let mut decoded =
        percent_decode_bytes(raw_path.as_bytes()).ok_or(SelectionUrlError::Malformed)?;
    if !decoded.starts_with(b"/") || decoded.contains(&0) {
        return Err(SelectionUrlError::Malformed);
    }
    while decoded.len() > 1 && decoded.ends_with(b"/") {
        decoded.pop();
    }
    if decoded
        .split(|&byte| byte == b'/')
        .any(|part| part == b"..")
    {
        return Err(SelectionUrlError::Malformed);
    }
    Ok(decoded)
}

#[cfg(any(target_os = "linux", target_os = "macos", test))]
fn is_valid_uri_scheme(scheme: &str) -> bool {
    let mut bytes = scheme.bytes();
    let Some(first) = bytes.next() else {
        return false;
    };
    first.is_ascii_alphabetic()
        && bytes.all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'+' | b'-' | b'.'))
}

#[cfg(any(target_os = "linux", target_os = "macos", test))]
fn percent_decode_bytes(input: &[u8]) -> Option<Vec<u8>> {
    let mut out = Vec::with_capacity(input.len());
    let mut index = 0;
    while index < input.len() {
        if input[index] == b'%' {
            let high = hex_value(*input.get(index + 1)?)?;
            let low = hex_value(*input.get(index + 2)?)?;
            // An escaped slash would turn one file name into a different path.
            let byte = (high << 4) | low;
            if byte == b'/' {
                return None;
            }
            out.push(byte);
            index += 3;
        } else {
            out.push(input[index]);
            index += 1;
        }
    }
    Some(out)
}

#[cfg(any(target_os = "linux", target_os = "macos", test))]
const fn hex_value(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}
