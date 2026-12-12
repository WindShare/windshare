use super::urls::{SelectionUrlError, parse_file_url_bytes};
use crate::MAX_SELECTED_ROOTS;
use objc2_foundation::{NSArray, NSString, NSURL};
use std::{ffi::OsString, os::unix::ffi::OsStringExt, path::PathBuf};

/// Parses local `file://` and Finder file-reference URLs from `application:openURLs:`.
///
/// Cloud placeholder detection remains the responsibility of Go `osfs`.
///
/// # Errors
/// Returns a categorized [`SelectionUrlError`] when the selection is empty, exceeds
/// [`crate::MAX_SELECTED_ROOTS`], or contains any non-local, unresolvable, or malformed URL.
pub fn parse_open_urls(urls: &[String]) -> Result<Vec<PathBuf>, SelectionUrlError> {
    validate_count(urls.len())?;
    urls.iter().map(|raw| resolve_file_url(raw)).collect()
}

pub(super) fn parse_native_urls(urls: &NSArray<NSURL>) -> Result<Vec<PathBuf>, SelectionUrlError> {
    validate_count(urls.count())?;
    urls.iter()
        .map(|url| {
            let raw = url.absoluteString().ok_or(SelectionUrlError::Malformed)?;
            resolve_file_url(&raw.to_string())
        })
        .collect()
}

const fn validate_count(count: usize) -> Result<(), SelectionUrlError> {
    match count {
        0 => Err(SelectionUrlError::Empty),
        1..=MAX_SELECTED_ROOTS => Ok(()),
        _ => Err(SelectionUrlError::TooManyItems),
    }
}

/// Resolves a macOS `file://` or `file:///.file/id=...` URL into a validated local path.
pub(super) fn resolve_file_url(raw_url: &str) -> Result<PathBuf, SelectionUrlError> {
    let ns_raw = NSString::from_str(raw_url);
    if let Some(url) = NSURL::URLWithString(&ns_raw)
        && url.isFileReferenceURL()
    {
        return resolve_file_reference_url(&url);
    }
    let bytes = parse_file_url_bytes(raw_url)?;
    Ok(PathBuf::from(OsString::from_vec(bytes)))
}

fn resolve_file_reference_url(url: &NSURL) -> Result<PathBuf, SelectionUrlError> {
    if !url.isFileURL() {
        return Err(SelectionUrlError::NonLocal);
    }
    if let Some(host) = url.host() {
        let host = host.to_string();
        if !host.is_empty() && !host.eq_ignore_ascii_case("localhost") {
            return Err(SelectionUrlError::NonLocal);
        }
    }
    if url.query().is_some() || url.fragment().is_some() {
        return Err(SelectionUrlError::Malformed);
    }
    // Local `file:///.file/id=...` URLs fail `filePathURL()` when the target has been
    // deleted, unmounted, or holds an invalid file ID; keep that distinct from remote items.
    let path_url = url.filePathURL().ok_or(SelectionUrlError::Unresolvable)?;
    if !path_url.isFileURL() || path_url.isFileReferenceURL() {
        return Err(SelectionUrlError::Unresolvable);
    }
    let resolved = path_url
        .absoluteString()
        .ok_or(SelectionUrlError::Malformed)?
        .to_string();
    let bytes = parse_file_url_bytes(&resolved)?;
    Ok(PathBuf::from(OsString::from_vec(bytes)))
}
