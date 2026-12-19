use serde::{Deserialize, Serialize};
use std::path::PathBuf;
use uuid::Uuid;

// Matches core/catalog.MaxSelectedRoots; the host remains the filesystem authority.
pub const MAX_SELECTED_ROOTS: usize = 4_096;

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq, Hash)]
#[serde(transparent)]
pub struct IntentId(Uuid);

impl Default for IntentId {
    fn default() -> Self {
        Self::new()
    }
}

impl IntentId {
    pub fn new() -> Self {
        Self(Uuid::new_v4())
    }
}

impl std::fmt::Display for IntentId {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        self.0.fmt(formatter)
    }
}

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum EntrySource {
    CommandLine,
    FileManager,
    ShareTarget,
    Picker,
    Drop,
    Repeat,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ShareIntent {
    pub id: IntentId,
    pub source: EntrySource,
    #[serde(with = "native_paths")]
    pub roots: Vec<PathBuf>,
}

/// Categorized validation error for a [`ShareIntent`]'s selected paths.
#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum IntentValidationError {
    Empty,
    TooManyRoots,
    RelativePath,
}

impl IntentValidationError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Empty => "empty_selection",
            Self::TooManyRoots => "too_many_items",
            Self::RelativePath => "relative_path",
        }
    }
}

impl std::fmt::Display for IntentValidationError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Empty => formatter.write_str("Select at least one file or folder"),
            Self::TooManyRoots => write!(
                formatter,
                "Select at most {MAX_SELECTED_ROOTS} files or folders."
            ),
            Self::RelativePath => formatter.write_str("Selected paths must be absolute"),
        }
    }
}

impl std::error::Error for IntentValidationError {}

/// Repeating these paths cannot succeed. No share operation owns them.
#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum SelectionError {
    Intent(IntentValidationError),
    NonUnicodePath,
    RequestTooLarge,
}

impl SelectionError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::Intent(error) => error.reason(),
            Self::NonUnicodePath => "non_unicode_path",
            Self::RequestTooLarge => "share_selection_too_large",
        }
    }
}

impl std::fmt::Display for SelectionError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Intent(error) => error.fmt(formatter),
            Self::NonUnicodePath => formatter.write_str(
                "A selected path cannot be represented as Unicode. Rename the file or folder and try again.",
            ),
            Self::RequestTooLarge => formatter.write_str(
                "The share request is too large. Select fewer files or folders and try again.",
            ),
        }
    }
}

impl ShareIntent {
    pub fn new(source: EntrySource, roots: Vec<PathBuf>) -> Self {
        Self::with_id(IntentId::new(), source, roots)
    }

    pub const fn with_id(id: IntentId, source: EntrySource, roots: Vec<PathBuf>) -> Self {
        Self { id, source, roots }
    }

    // Windows must reject an invalid count before allocating or opening any items.
    pub(crate) const fn validate_root_count(count: usize) -> Result<(), IntentValidationError> {
        match count {
            0 => Err(IntentValidationError::Empty),
            1..=MAX_SELECTED_ROOTS => Ok(()),
            _ => Err(IntentValidationError::TooManyRoots),
        }
    }

    /// # Errors
    /// Rejects an empty, excessive, or relative-path selection.
    pub fn validate(&self) -> Result<(), IntentValidationError> {
        Self::validate_root_count(self.roots.len())?;
        if self.roots.iter().any(|path| !path.is_absolute()) {
            return Err(IntentValidationError::RelativePath);
        }
        Ok(())
    }
}

// IPC must not replace unpaired UTF-16 surrogates before the host can explicitly
// reject an unsupported path. JSON strings and PathBuf's serde impl cannot do this.
mod native_paths {
    use serde::{Deserialize, Deserializer, Serialize, Serializer};
    use std::{ffi::OsString, path::PathBuf};

    #[cfg(windows)]
    type Unit = u16;
    #[cfg(not(windows))]
    type Unit = u8;

    pub fn serialize<S: Serializer>(paths: &[PathBuf], serializer: S) -> Result<S::Ok, S::Error> {
        let encoded: Vec<Vec<Unit>> = paths
            .iter()
            .map(|path| {
                #[cfg(windows)]
                {
                    use std::os::windows::ffi::OsStrExt;
                    path.as_os_str().encode_wide().collect()
                }
                #[cfg(not(windows))]
                {
                    use std::os::unix::ffi::OsStrExt;
                    path.as_os_str().as_bytes().to_vec()
                }
            })
            .collect();
        encoded.serialize(serializer)
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(
        deserializer: D,
    ) -> Result<Vec<PathBuf>, D::Error> {
        Vec::<Vec<Unit>>::deserialize(deserializer).map(|paths| {
            paths
                .into_iter()
                .map(|path| {
                    #[cfg(windows)]
                    {
                        use std::os::windows::ffi::OsStringExt;
                        PathBuf::from(OsString::from_wide(&path))
                    }
                    #[cfg(not(windows))]
                    {
                        use std::os::unix::ffi::OsStringExt;
                        PathBuf::from(OsString::from_vec(path))
                    }
                })
                .collect()
        })
    }
}
