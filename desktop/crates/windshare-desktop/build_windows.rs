#[path = "windows_ico.rs"]
mod windows_ico;

pub use windows_ico::{APP_ICO_SIZES, SYMBOL_MAX_SIDE, encode_ico};

use std::path::{Path, PathBuf};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct WindowsVersion {
    pub major: u16,
    pub minor: u16,
    pub patch: u16,
    pub build: u16,
}

impl WindowsVersion {
    pub fn comma_separated(self) -> String {
        format!(
            "{},{},{},{}",
            self.major, self.minor, self.patch, self.build
        )
    }

    pub fn dot_separated(self) -> String {
        format!(
            "{}.{}.{}.{}",
            self.major, self.minor, self.patch, self.build
        )
    }
}

/// Resolves the four-part Win32 PE version from packaging environment variables or `CARGO_PKG_VERSION`.
///
/// Restricts `WINDSHARE_RELEASE_VERSION` to the `release` channel and rejects conflicting
/// `WINDSHARE_PACKAGE_VERSION` and `WINDSHARE_RELEASE_VERSION` inputs so PE metadata cannot
/// drift from the release version stamped on the installer and bundled CLI.
pub fn resolve_windows_version(
    channel: &str,
    package_version: Option<&str>,
    release_version: Option<&str>,
    cargo_pkg_version: &str,
) -> Result<WindowsVersion, String> {
    let resolved_channel = resolve_install_channel(Some(channel))?;
    let trimmed_release = non_empty(release_version);
    if resolved_channel != "release" && trimmed_release.is_some() {
        return Err(
            "WINDSHARE_RELEASE_VERSION requires WINDSHARE_INSTALL_CHANNEL=\"release\" \
             (use WINDSHARE_PACKAGE_VERSION to pin a development build version)"
                .to_string(),
        );
    }
    let parsed_package = non_empty(package_version)
        .map(parse_four_part_version)
        .transpose()?;
    let parsed_release = trimmed_release.map(parse_release_version).transpose()?;
    match (parsed_package, parsed_release) {
        (Some(pkg), Some(rel)) if pkg != rel => Err(format!(
            "conflicting WINDSHARE_PACKAGE_VERSION ({}) and WINDSHARE_RELEASE_VERSION ({})",
            pkg.dot_separated(),
            rel.dot_separated()
        )),
        (Some(pkg), _) => Ok(pkg),
        (None, Some(rel)) => Ok(rel),
        (None, None) => parse_three_part_version(cargo_pkg_version),
    }
}

/// Resolves the Windows installation channel using the same strict contract as `windshare-activation`.
pub fn resolve_install_channel(raw: Option<&str>) -> Result<&'static str, String> {
    match raw {
        None | Some("development") => Ok("development"),
        Some("release") => Ok("release"),
        Some(other) => Err(format!(
            "WINDSHARE_INSTALL_CHANNEL must be \"development\" or \"release\" when set (got {other:?})"
        )),
    }
}

fn non_empty(value: Option<&str>) -> Option<&str> {
    value.map(str::trim).filter(|trimmed| !trimmed.is_empty())
}

fn parse_u16_component(raw: &str, context: &str) -> Result<u16, String> {
    if raw.is_empty() || (raw.len() > 1 && raw.starts_with('0')) {
        return Err(format!("invalid {context} component {raw:?}"));
    }
    if !raw.bytes().all(|byte| byte.is_ascii_digit()) {
        return Err(format!("invalid {context} component {raw:?}"));
    }
    raw.parse::<u16>()
        .map_err(|_| format!("{context} component {raw:?} exceeds 65535"))
}

fn parse_four_part_version(raw: &str) -> Result<WindowsVersion, String> {
    let parts: Vec<&str> = raw.split('.').collect();
    if parts.len() != 4 {
        return Err(format!(
            "WINDSHARE_PACKAGE_VERSION must have four numeric components (got {raw:?})"
        ));
    }
    Ok(WindowsVersion {
        major: parse_u16_component(parts[0], "WINDSHARE_PACKAGE_VERSION")?,
        minor: parse_u16_component(parts[1], "WINDSHARE_PACKAGE_VERSION")?,
        patch: parse_u16_component(parts[2], "WINDSHARE_PACKAGE_VERSION")?,
        build: parse_u16_component(parts[3], "WINDSHARE_PACKAGE_VERSION")?,
    })
}

fn parse_release_version(raw: &str) -> Result<WindowsVersion, String> {
    let Some(stripped) = raw.strip_prefix('v') else {
        return Err(format!(
            "WINDSHARE_RELEASE_VERSION must start with 'v' (got {raw:?})"
        ));
    };
    let parts: Vec<&str> = stripped.split('.').collect();
    if parts.len() != 3 {
        return Err(format!(
            "WINDSHARE_RELEASE_VERSION must have form vX.Y.Z (got {raw:?})"
        ));
    }
    Ok(WindowsVersion {
        major: parse_u16_component(parts[0], "WINDSHARE_RELEASE_VERSION")?,
        minor: parse_u16_component(parts[1], "WINDSHARE_RELEASE_VERSION")?,
        patch: parse_u16_component(parts[2], "WINDSHARE_RELEASE_VERSION")?,
        build: 0,
    })
}

fn parse_three_part_version(raw: &str) -> Result<WindowsVersion, String> {
    let core = raw.split(['-', '+']).next().unwrap_or(raw);
    let parts: Vec<&str> = core.split('.').collect();
    if parts.len() != 3 {
        return Err(format!("invalid Cargo package version {raw:?}"));
    }
    Ok(WindowsVersion {
        major: parse_u16_component(parts[0], "CARGO_PKG_VERSION")?,
        minor: parse_u16_component(parts[1], "CARGO_PKG_VERSION")?,
        patch: parse_u16_component(parts[2], "CARGO_PKG_VERSION")?,
        build: 0,
    })
}

fn escape_rc_string(value: &str) -> Result<String, String> {
    if value.chars().any(char::is_control) {
        return Err(format!(
            "Windows resource string must not contain control characters: {value:?}"
        ));
    }
    let mut escaped = String::with_capacity(value.len());
    for ch in value.chars() {
        match ch {
            '\\' => escaped.push_str("\\\\"),
            '"' => escaped.push_str("\"\""),
            other => escaped.push(other),
        }
    }
    Ok(escaped)
}

/// Renders the Win32 `.rc` resource definition containing the application icon and version metadata.
pub fn render_resource_script(
    icon_filename: &str,
    version: WindowsVersion,
    channel: &str,
) -> Result<String, String> {
    let escaped_icon = escape_rc_string(icon_filename)?;
    let description = match channel {
        "release" => "WindShare",
        "development" => "WindShare (Development)",
        other => {
            return Err(format!(
                "unsupported Windows installation channel {other:?} for resource script"
            ));
        }
    };
    let dot = version.dot_separated();
    let comma = version.comma_separated();
    // Embed only ICON and VERSIONINFO so GPUI's RT_MANIFEST (#1) remains the single
    // manifest authority until mt.exe merges packaging identity declarations.
    Ok(format!(
        "1 ICON \"{escaped_icon}\"\n\
         \n\
         1 VERSIONINFO\n\
         FILEVERSION {comma}\n\
         PRODUCTVERSION {comma}\n\
         FILEFLAGSMASK 0x3fL\n\
         FILEFLAGS 0x0L\n\
         FILEOS 0x40004L\n\
         FILETYPE 0x1L\n\
         FILESUBTYPE 0x0L\n\
         BEGIN\n\
           BLOCK \"StringFileInfo\"\n\
           BEGIN\n\
             BLOCK \"040904B0\"\n\
             BEGIN\n\
               VALUE \"CompanyName\", \"WindShare\"\n\
               VALUE \"FileDescription\", \"{description}\"\n\
               VALUE \"FileVersion\", \"{dot}\"\n\
               VALUE \"InternalName\", \"windshare\"\n\
               VALUE \"LegalCopyright\", \"AGPL-3.0-or-later\"\n\
               VALUE \"OriginalFilename\", \"windshare.exe\"\n\
               VALUE \"ProductName\", \"WindShare\"\n\
               VALUE \"ProductVersion\", \"{dot}\"\n\
             END\n\
           END\n\
           BLOCK \"VarFileInfo\"\n\
           BEGIN\n\
             VALUE \"Translation\", 0x0409, 1200\n\
           END\n\
         END\n"
    ))
}

/// Maps the build host architecture (`std::env::consts::ARCH`) to Windows SDK `bin/<version>/<arch>`
/// directories in priority order (ARM64 hosts fall back to x64 SDK tools when arm64 tools are absent).
pub fn windows_sdk_arch_candidates(host_arch: &str) -> Result<&'static [&'static str], String> {
    match host_arch {
        "x86_64" => Ok(&["x64"]),
        "aarch64" => Ok(&["arm64", "x64"]),
        "x86" => Ok(&["x86"]),
        other => Err(format!(
            "unsupported Windows SDK host architecture {other:?}"
        )),
    }
}

/// Parses a Windows SDK directory version (`10.0.<build>.0`) into a sortable tuple.
pub fn parse_sdk_version(name: &str) -> Option<(u32, u32, u32, u32)> {
    let parts: Vec<&str> = name.split('.').collect();
    if parts.len() != 4 {
        return None;
    }
    Some((
        parts[0].parse().ok()?,
        parts[1].parse().ok()?,
        parts[2].parse().ok()?,
        parts[3].parse().ok()?,
    ))
}

/// Picks the highest-versioned Windows SDK `rc.exe` candidate from `(dir_name, path)` pairs.
pub fn select_newest_sdk_rc<'a, I>(candidates: I) -> Option<PathBuf>
where
    I: IntoIterator<Item = (&'a str, PathBuf)>,
{
    candidates
        .into_iter()
        .filter_map(|(name, path)| parse_sdk_version(name).map(|ver| (ver, path)))
        .max_by_key(|(ver, _)| *ver)
        .map(|(_, path)| path)
}

/// Locates `rc.exe` inside a Windows Kits `bin` directory using ordered host architecture candidates.
pub fn find_sdk_rc_in_dir(kits_bin_dir: &Path, sdk_arches: &[&str]) -> Option<PathBuf> {
    let entries = std::fs::read_dir(kits_bin_dir).ok()?;
    let mut named_paths = Vec::new();
    for entry in entries.flatten() {
        let Ok(file_type) = entry.file_type() else {
            continue;
        };
        if !file_type.is_dir() {
            continue;
        }
        let Some(name) = entry.file_name().into_string().ok() else {
            continue;
        };
        for sdk_arch in sdk_arches {
            let candidate = entry.path().join(sdk_arch).join("rc.exe");
            if candidate.is_file() {
                named_paths.push((name, candidate));
                break;
            }
        }
    }
    select_newest_sdk_rc(
        named_paths
            .iter()
            .map(|(name, path)| (name.as_str(), path.clone())),
    )
}
