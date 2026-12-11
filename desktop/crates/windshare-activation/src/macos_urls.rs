#[cfg(test)]
#[path = "macos_urls_tests.rs"]
mod tests;

/// Categorized rejection reasons for macOS `openURLs` and `NSServices` selections.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SelectionUrlError {
    Empty,
    TooManyItems,
    NonLocal,
    Malformed,
}

impl SelectionUrlError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Empty => "empty_selection",
            Self::TooManyItems => "too_many_items",
            Self::NonLocal => "non_local_item",
            Self::Malformed => "malformed_file_url",
        }
    }

    /// Formats a user-facing error for the given BCP-47 / POSIX locale tag.
    pub fn localized_message(self, locale: Option<&str>) -> &'static str {
        if is_chinese_locale(locale) {
            match self {
                Self::Empty => "未收到本地文件或文件夹。请选择本地文件或文件夹后重试。",
                Self::TooManyItems => "选择的项目过多，请直接分享它们所在的文件夹。",
                Self::NonLocal => {
                    "所选项目中包含非本地文件或文件夹。请选择本地文件或文件夹后重试。"
                }
                Self::Malformed => "所选文件路径无效。请选择有效的本地文件或文件夹后重试。",
            }
        } else {
            match self {
                Self::Empty => {
                    "No local files or folders were received. Please select local files or folders and try again."
                }
                Self::TooManyItems => {
                    "Too many selected paths; share their containing folder instead."
                }
                Self::NonLocal => {
                    "One or more selected items are not local files or folders. Please select local files or folders and try again."
                }
                Self::Malformed => {
                    "One or more selected file paths are invalid. Please select local files or folders and try again."
                }
            }
        }
    }

    #[cfg(target_os = "macos")]
    pub fn message(self) -> &'static str {
        self.localized_message(sys_locale::get_locale().as_deref())
    }
}

pub fn is_chinese_locale(locale: Option<&str>) -> bool {
    locale
        .unwrap_or_default()
        .split(['-', '_', '.', '@'])
        .next()
        .is_some_and(|language| language.eq_ignore_ascii_case("zh"))
}

/// Decodes a macOS `file://` URL into raw POSIX path bytes without lossy UTF-8 conversion.
///
/// Accepts empty (`file:///...`) and `localhost` (`file://localhost/...`) authorities,
/// rejects non-`file://` schemes, remote hosts, query/fragment components, invalid
/// percent escapes, `%00` NUL bytes, and parent-directory (`..`) traversal segments, and
/// trims trailing slashes on non-root paths so folders match picker and CLI selections.
///
/// # Errors
/// Returns [`SelectionUrlError::NonLocal`] for non-local schemes or hosts, or
/// [`SelectionUrlError::Malformed`] for malformed, NUL-containing, or traversal URLs.
pub fn parse_file_url_bytes(raw: &str) -> Result<Vec<u8>, SelectionUrlError> {
    let (scheme, rest) = raw.split_once("://").ok_or(SelectionUrlError::Malformed)?;
    if !scheme.eq_ignore_ascii_case("file") {
        return Err(SelectionUrlError::NonLocal);
    }
    let path_start = rest.find('/').ok_or(SelectionUrlError::Malformed)?;
    let authority = &rest[..path_start];
    if !authority.is_empty() && !authority.eq_ignore_ascii_case("localhost") {
        return Err(SelectionUrlError::NonLocal);
    }
    let raw_path = &rest[path_start..];
    if raw_path.contains(['?', '#']) {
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
