#[cfg(test)]
#[path = "macos_urls_tests.rs"]
mod tests;

#[cfg(target_os = "macos")]
pub const EMPTY_SELECTION_ERROR: &str =
    "No local files or folders were received. Please select local files or folders and try again.";
pub const NON_LOCAL_ERROR: &str = "One or more selected items are not local files or folders. Please select local files or folders and try again.";
#[cfg(target_os = "macos")]
pub const CLOUD_PLACEHOLDER_ERROR: &str = "This item isn’t fully downloaded on this device. Make it available on this device, then share it again.";

// macOS `<sys/stat.h>` `SF_DATALESS`: APFS/FileProvider evicted cloud placeholder.
const SF_DATALESS: u32 = 0x4000_0000;
const ICLOUD_SUFFIX: &[u8] = b".icloud";

/// Decodes a macOS `file://` URL into raw POSIX path bytes without lossy UTF-8 conversion.
///
/// Accepts empty (`file:///...`) and `localhost` (`file://localhost/...`) authorities,
/// rejects remote hosts, query/fragment components, invalid percent escapes, NUL bytes,
/// and parent-directory (`..`) traversal segments, and trims trailing slashes on non-root
/// paths so folders match picker and CLI selections.
///
/// # Errors
/// Returns [`NON_LOCAL_ERROR`] whenever `raw` is not a direct local `file://` path.
pub fn parse_file_url_bytes(raw: &str) -> Result<Vec<u8>, &'static str> {
    let (scheme, rest) = raw.split_once("://").ok_or(NON_LOCAL_ERROR)?;
    if !scheme.eq_ignore_ascii_case("file") {
        return Err(NON_LOCAL_ERROR);
    }
    let path_start = rest.find('/').ok_or(NON_LOCAL_ERROR)?;
    let authority = &rest[..path_start];
    if !authority.is_empty() && !authority.eq_ignore_ascii_case("localhost") {
        return Err(NON_LOCAL_ERROR);
    }
    let raw_path = &rest[path_start..];
    if raw_path.contains(['?', '#']) {
        return Err(NON_LOCAL_ERROR);
    }
    let mut decoded = percent_decode_bytes(raw_path.as_bytes()).ok_or(NON_LOCAL_ERROR)?;
    if !decoded.starts_with(b"/") || decoded.contains(&0) {
        return Err(NON_LOCAL_ERROR);
    }
    while decoded.len() > 1 && decoded.ends_with(b"/") {
        decoded.pop();
    }
    if decoded
        .split(|&byte| byte == b'/')
        .any(|part| part == b"..")
    {
        return Err(NON_LOCAL_ERROR);
    }
    Ok(decoded)
}

/// Reports whether a filename matches Finder / iCloud Drive's evicted `.name.icloud` stub.
pub fn is_icloud_placeholder_name(file_name: &[u8]) -> bool {
    file_name.len() > ICLOUD_SUFFIX.len() + 1
        && file_name.starts_with(b".")
        && file_name.ends_with(ICLOUD_SUFFIX)
}

/// Reports whether macOS `stat.st_flags` marks an evicted dataless cloud placeholder.
pub const fn is_dataless_flags(st_flags: u32) -> bool {
    st_flags & SF_DATALESS != 0
}

/// Recognizes macOS Launch Services Process Serial Number arguments (`-psn_0_12345`).
pub fn is_macos_psn_arg(argument: &str) -> bool {
    argument.strip_prefix("-psn_").is_some_and(|rest| {
        !rest.is_empty()
            && rest
                .bytes()
                .all(|byte| byte.is_ascii_digit() || byte == b'_')
    })
}

fn percent_decode_bytes(input: &[u8]) -> Option<Vec<u8>> {
    let mut out = Vec::with_capacity(input.len());
    let mut index = 0;
    while index < input.len() {
        if input[index] == b'%' {
            let high = hex_value(*input.get(index + 1)?)?;
            let low = hex_value(*input.get(index + 2)?)?;
            out.push((high << 4) | low);
            index += 3;
        } else {
            out.push(input[index]);
            index += 1;
        }
    }
    Some(out)
}

const fn hex_value(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}
