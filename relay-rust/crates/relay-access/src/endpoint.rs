//! Relay mount spelling shared by node configuration, discovery and enrollment.
use core::fmt;
use percent_encoding::percent_decode_str;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum MountPathError {
    InvalidEscape,
    InvalidUtf8,
    DotSegment,
}

impl fmt::Display for MountPathError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::InvalidEscape => "public endpoint path contains an invalid percent escape",
            Self::InvalidUtf8 => "public endpoint path is not valid UTF-8",
            Self::DotSegment => "public endpoint path must not contain dot segments",
        })
    }
}

impl core::error::Error for MountPathError {}

/// Validate the original path before URL normalization can erase dot segments.
/// Decode once for validation only: escaped slashes and hex case are identity bytes.
///
/// # Errors
/// Rejects malformed escapes, invalid UTF-8 and decoded dot segments.
pub fn validate_mount_path(path: &str) -> Result<(), MountPathError> {
    for segment in path.split('/') {
        // The decoder preserves malformed escapes literally, so check their syntax first.
        for (index, _) in segment.match_indices('%') {
            if !segment
                .as_bytes()
                .get(index + 1..index + 3)
                .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
            {
                return Err(MountPathError::InvalidEscape);
            }
        }
        let decoded = percent_decode_str(segment)
            .decode_utf8()
            .map_err(|_| MountPathError::InvalidUtf8)?;
        if matches!(decoded.as_ref(), "." | "..") {
            return Err(MountPathError::DotSegment);
        }
    }
    Ok(())
}
