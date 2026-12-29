//! Structured node binary build identity shared between relay nodes and the authority.
use alloc::{string::String, string::ToString};
use core::{fmt, str::FromStr};
use serde::{Deserialize, Serialize, Serializer};

#[path = "build_format.rs"]
mod format;

pub use format::{COMMIT_HEX_LEN, MAX_RELEASE_LEN, is_valid_commit, is_valid_release};

pub const SHORT_COMMIT_LEN: usize = 8;

/// Public Gossip only needs a release label or a short revision. Keep the
/// complete build identity and working-tree state on the authority channel.
#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(try_from = "String")]
pub struct PublicVersion(String);

impl From<&NodeBuild> for PublicVersion {
    fn from(build: &NodeBuild) -> Self {
        Self(
            build
                .release_str()
                .unwrap_or_else(|| build.short_commit())
                .to_string(),
        )
    }
}

impl TryFrom<String> for PublicVersion {
    type Error = &'static str;

    fn try_from(value: String) -> Result<Self, Self::Error> {
        if is_valid_release(&value)
            || (value.len() == SHORT_COMMIT_LEN && format::is_lower_hex(&value))
        {
            Ok(Self(value))
        } else {
            Err("expected a release tag or short commit")
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum BuildError {
    InvalidCommit,
    InvalidRelease,
    DirtyRelease,
}

impl fmt::Display for BuildError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::InvalidCommit => {
                f.write_str("build commit must be a 40-character lowercase hex SHA")
            }
            Self::InvalidRelease => {
                f.write_str("build release must have the form vX.Y.Z without leading zeroes")
            }
            Self::DirtyRelease => f.write_str("release build cannot be marked dirty"),
        }
    }
}

impl core::error::Error for BuildError {}

/// Validated 40-character lowercase hexadecimal Git commit SHA.
#[derive(Clone, Debug, Eq, PartialEq, Hash)]
pub struct CommitSha(String);

impl CommitSha {
    /// Parses a canonical 40-character lowercase hex SHA.
    ///
    /// # Errors
    /// Rejects SHAs of any other length or containing uppercase/non-hex characters.
    pub fn parse(value: &str) -> Result<Self, BuildError> {
        if !is_valid_commit(value) {
            return Err(BuildError::InvalidCommit);
        }
        Ok(Self(value.to_string()))
    }

    pub fn as_str(&self) -> &str {
        &self.0
    }

    pub fn short(&self) -> &str {
        // Construction guarantees 40 ASCII hex bytes, so slicing at SHORT_COMMIT_LEN cannot panic.
        &self.0[..SHORT_COMMIT_LEN]
    }
}

impl AsRef<str> for CommitSha {
    fn as_ref(&self) -> &str {
        self.as_str()
    }
}

impl fmt::Display for CommitSha {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl FromStr for CommitSha {
    type Err = BuildError;

    fn from_str(value: &str) -> Result<Self, Self::Err> {
        Self::parse(value)
    }
}

/// Validated semantic release tag (`vX.Y.Z`).
#[derive(Clone, Debug, Eq, PartialEq, Hash)]
pub struct ReleaseVersion(String);

impl ReleaseVersion {
    /// Parses a canonical release version tag (`vX.Y.Z`).
    ///
    /// # Errors
    /// Rejects non-canonical versions, leading zeroes, prerelease/build suffixes, or oversized tags.
    pub fn parse(value: &str) -> Result<Self, BuildError> {
        if !is_valid_release(value) {
            return Err(BuildError::InvalidRelease);
        }
        Ok(Self(value.to_string()))
    }

    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl AsRef<str> for ReleaseVersion {
    fn as_ref(&self) -> &str {
        self.as_str()
    }
}

impl fmt::Display for ReleaseVersion {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl FromStr for ReleaseVersion {
    type Err = BuildError;

    fn from_str(value: &str) -> Result<Self, Self::Err> {
        Self::parse(value)
    }
}

#[expect(
    clippy::trivially_copy_pass_by_ref,
    reason = "serde skip_serializing_if passes fields by reference"
)]
const fn is_false(value: &bool) -> bool {
    !*value
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct WireNodeBuild {
    #[serde(default)]
    release: Option<String>,
    commit: String,
    #[serde(default)]
    dirty: bool,
}

#[derive(Serialize)]
struct WireNodeBuildRef<'a> {
    #[serde(skip_serializing_if = "Option::is_none")]
    release: Option<&'a str>,
    commit: &'a str,
    #[serde(skip_serializing_if = "is_false")]
    dirty: bool,
}

/// Identifies the binary running on a node.
///
/// Official releases carry both a semantic release tag and the exact commit SHA
/// and can never be dirty by construction. Unreleased builds carry a commit SHA
/// and whether the build tree contained uncommitted changes.
#[derive(Clone, Debug, Eq, PartialEq, Deserialize)]
#[serde(try_from = "WireNodeBuild")]
pub enum NodeBuild {
    Release {
        release: ReleaseVersion,
        commit: CommitSha,
    },
    Revision {
        commit: CommitSha,
        dirty: bool,
    },
}

impl NodeBuild {
    /// Constructs a validated build identity.
    ///
    /// # Errors
    /// Rejects malformed commits, malformed release tags, or dirty release builds.
    pub fn from_parts(
        release: Option<&str>,
        commit: &str,
        dirty: bool,
    ) -> Result<Self, BuildError> {
        let commit = CommitSha::parse(commit)?;
        match release {
            Some(tag) => {
                let release = ReleaseVersion::parse(tag)?;
                if dirty {
                    return Err(BuildError::DirtyRelease);
                }
                Ok(Self::Release { release, commit })
            }
            None => Ok(Self::Revision { commit, dirty }),
        }
    }

    pub const fn release(&self) -> Option<&ReleaseVersion> {
        match self {
            Self::Release { release, .. } => Some(release),
            Self::Revision { .. } => None,
        }
    }

    pub fn release_str(&self) -> Option<&str> {
        self.release().map(ReleaseVersion::as_str)
    }

    pub const fn commit(&self) -> &CommitSha {
        match self {
            Self::Release { commit, .. } | Self::Revision { commit, .. } => commit,
        }
    }

    pub const fn is_dirty(&self) -> bool {
        match self {
            Self::Release { .. } => false,
            Self::Revision { dirty, .. } => *dirty,
        }
    }

    pub fn short_commit(&self) -> &str {
        self.commit().short()
    }
}

impl TryFrom<WireNodeBuild> for NodeBuild {
    type Error = BuildError;

    fn try_from(wire: WireNodeBuild) -> Result<Self, Self::Error> {
        Self::from_parts(wire.release.as_deref(), &wire.commit, wire.dirty)
    }
}

impl Serialize for NodeBuild {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        WireNodeBuildRef {
            release: self.release_str(),
            commit: self.commit().as_str(),
            dirty: self.is_dirty(),
        }
        .serialize(serializer)
    }
}

impl fmt::Display for NodeBuild {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Release { release, commit } => write!(f, "{release} ({commit})"),
            Self::Revision {
                commit,
                dirty: true,
            } => write!(f, "{commit}-dirty"),
            Self::Revision {
                commit,
                dirty: false,
            } => f.write_str(commit.as_str()),
        }
    }
}

#[cfg(test)]
#[path = "build_tests.rs"]
mod tests;
