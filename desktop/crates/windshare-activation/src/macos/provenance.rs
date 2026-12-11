use crate::{
    MAX_SELECTED_ROOTS,
    macos_urls::{
        CLOUD_PLACEHOLDER_ERROR, EMPTY_SELECTION_ERROR, NON_LOCAL_ERROR, is_dataless_flags,
        is_icloud_placeholder_name,
    },
};
use std::{
    fs,
    os::{macos::fs::MetadataExt, unix::ffi::OsStrExt},
    path::{Component, Path, PathBuf},
};

/// Validates macOS file/folder paths before admitting them into a `ShareIntent`.
///
/// Rejects empty or oversized selections, non-absolute or traversal paths, and
/// evicted iCloud / `FileProvider` placeholders (`*.icloud` stubs or `SF_DATALESS`
/// files) without hydrating them on demand.
///
/// # Errors
/// Returns a user-facing rejection message suitable for in-app or Services display.
pub fn validate_selection(roots: Vec<PathBuf>) -> Result<Vec<PathBuf>, String> {
    if roots.is_empty() {
        return Err(EMPTY_SELECTION_ERROR.into());
    }
    if roots.len() > MAX_SELECTED_ROOTS {
        return Err("Too many selected paths; share their containing folder instead".into());
    }
    for (index, path) in roots.iter().enumerate() {
        validate_path(path, index, roots.len())?;
    }
    Ok(roots)
}

fn validate_path(path: &Path, item_index: usize, item_count: usize) -> Result<(), String> {
    if !path.is_absolute()
        || path
            .components()
            .any(|part| matches!(part, Component::ParentDir))
    {
        return Err(reject(
            "non_direct_absolute_path",
            item_index,
            item_count,
            path,
            NON_LOCAL_ERROR,
        ));
    }
    if path
        .file_name()
        .is_some_and(|name| is_icloud_placeholder_name(name.as_bytes()))
    {
        return Err(reject(
            "icloud_placeholder_name",
            item_index,
            item_count,
            path,
            CLOUD_PLACEHOLDER_ERROR,
        ));
    }
    // `symlink_metadata` inspects APFS flags without hydrating dataless cloud files.
    if let Ok(metadata) = fs::symlink_metadata(path) {
        if is_dataless_flags(metadata.st_flags()) {
            return Err(reject(
                "dataless_placeholder",
                item_index,
                item_count,
                path,
                CLOUD_PLACEHOLDER_ERROR,
            ));
        }
        if metadata.file_type().is_symlink()
            && let Ok(target_meta) = fs::metadata(path)
            && is_dataless_flags(target_meta.st_flags())
        {
            return Err(reject(
                "dataless_symlink_target",
                item_index,
                item_count,
                path,
                CLOUD_PLACEHOLDER_ERROR,
            ));
        }
    }
    Ok(())
}

fn reject(
    reason: &'static str,
    item_index: usize,
    item_count: usize,
    path: &Path,
    message: &'static str,
) -> String {
    // Support logs stay path-free; raw paths stay behind explicit debug tracing.
    tracing::warn!(
        event = "activation.macos_provenance_rejected",
        reason,
        item_index,
        item_count
    );
    tracing::debug!(
        event = "activation.macos_provenance_rejected_path",
        reason,
        item_index,
        path = ?path
    );
    message.into()
}
