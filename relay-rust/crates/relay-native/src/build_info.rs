//! Compile-time binary build identity embedded by `build.rs`.
use windshare_relay_access::build::NodeBuild;

pub const UNSTAMPED_LABEL: &str = "unstamped";

/// Returns the validated build identity embedded in this binary, if stamped.
pub fn build_info() -> Option<NodeBuild> {
    parse_build_info(
        option_env!("WINDSHARE_RESOLVED_BUILD_RELEASE"),
        option_env!("WINDSHARE_RESOLVED_BUILD_COMMIT"),
        option_env!("WINDSHARE_RESOLVED_BUILD_DIRTY"),
    )
}

pub fn parse_build_info(
    release: Option<&str>,
    commit: Option<&str>,
    dirty: Option<&str>,
) -> Option<NodeBuild> {
    let commit = commit.map(str::trim).filter(|value| !value.is_empty())?;
    let release = release.map(str::trim).filter(|value| !value.is_empty());
    let dirty = matches!(dirty.map(str::trim), Some("true" | "1"));
    NodeBuild::from_parts(release, commit, dirty).ok()
}

pub fn version_line(build: Option<&NodeBuild>) -> String {
    build.map_or_else(
        || format!("wsrelay {UNSTAMPED_LABEL}"),
        |info| format!("wsrelay {info}"),
    )
}

#[cfg(test)]
#[path = "build_info_tests.rs"]
mod tests;
