use super::provenance::validate_selection;
use crate::macos_urls::{EMPTY_SELECTION_ERROR, parse_file_url_bytes};
use std::{ffi::OsString, os::unix::ffi::OsStringExt, path::PathBuf};

/// Parses local `file://` URLs delivered by macOS `application:openURLs:` into
/// validated filesystem roots ready for a [`crate::ShareIntent`].
///
/// # Errors
/// Returns an actionable user-facing error if the selection is empty, contains
/// non-local or malformed URLs, exceeds [`crate::MAX_SELECTED_ROOTS`], or
/// references an evicted iCloud / `FileProvider` placeholder.
pub fn parse_open_urls(urls: &[String]) -> Result<Vec<PathBuf>, String> {
    if urls.is_empty() {
        return Err(EMPTY_SELECTION_ERROR.into());
    }
    let mut roots = Vec::with_capacity(urls.len());
    for raw in urls {
        let bytes = parse_file_url_bytes(raw)?;
        roots.push(PathBuf::from(OsString::from_vec(bytes)));
    }
    validate_selection(roots)
}
