#[cfg(target_os = "windows")]
mod build_windows;

#[cfg(target_os = "windows")]
mod windows_resources {
    use super::build_windows::{
        APP_ICO_SIZES, SYMBOL_MAX_SIDE, encode_ico, find_sdk_rc_in_dir, render_resource_script,
        resolve_install_channel, resolve_windows_version, windows_sdk_arch_candidates,
    };
    use std::{
        env, fs,
        path::{Path, PathBuf},
        process::Command,
    };

    const SPIRIT_MARK_SVG: &[u8] = include_bytes!("assets/spirit-mark.svg");
    const SPIRIT_SYMBOL_SVG: &[u8] = include_bytes!("assets/spirit-symbol.svg");
    const ICON_FILENAME: &str = "windshare-app.ico";
    const RC_FILENAME: &str = "windshare.rc";
    const RES_FILENAME: &str = "windshare.res";

    pub fn embed() {
        for var in [
            "WINDSHARE_PACKAGE_VERSION",
            "WINDSHARE_RELEASE_VERSION",
            "WINDSHARE_INSTALL_CHANNEL",
            "ProgramFiles(x86)",
            "WINDSHARE_WINDOWS_SDK_BIN",
            "WindowsSdkDir",
            "WindowsSDKVersion",
        ] {
            println!("cargo:rerun-if-env-changed={var}");
        }
        println!("cargo:rerun-if-changed=assets/spirit-mark.svg");
        println!("cargo:rerun-if-changed=assets/spirit-symbol.svg");

        let raw_channel = env::var("WINDSHARE_INSTALL_CHANNEL").ok();
        let channel = resolve_install_channel(raw_channel.as_deref())
            .unwrap_or_else(|error| panic!("{error}"));
        let package_version = env::var("WINDSHARE_PACKAGE_VERSION").ok();
        let release_version = env::var("WINDSHARE_RELEASE_VERSION").ok();
        let cargo_pkg_version = env::var("CARGO_PKG_VERSION").expect("CARGO_PKG_VERSION");
        let version = resolve_windows_version(
            channel,
            package_version.as_deref(),
            release_version.as_deref(),
            &cargo_pkg_version,
        )
        .unwrap_or_else(|error| panic!("Invalid Windows desktop version metadata: {error}"));

        let out_dir = PathBuf::from(env::var_os("OUT_DIR").expect("OUT_DIR"));
        let ico_bytes = render_app_ico().expect("render Windows application icon");
        fs::write(out_dir.join(ICON_FILENAME), ico_bytes).expect("write windshare-app.ico");

        let rc_script = render_resource_script(ICON_FILENAME, version, channel)
            .expect("render Windows resource script");
        fs::write(out_dir.join(RC_FILENAME), rc_script).expect("write windshare.rc");

        // `rc.exe` runs on the build host and produces an architecture-independent `.res` file,
        // so select the SDK binary directory using the host architecture (falling back to x64 on arm64).
        let sdk_arches = windows_sdk_arch_candidates(std::env::consts::ARCH)
            .expect("supported Windows SDK host architecture");
        let res_path = out_dir.join(RES_FILENAME);
        compile_rc(&out_dir, &res_path, sdk_arches);
        println!("cargo:rustc-link-arg-bin=windshare={}", res_path.display());
        if env::var_os("CARGO_FEATURE_WINDOWS_INSTALLER").is_some() {
            println!(
                "cargo:rustc-link-arg-bin=windshare-probe={}",
                res_path.display()
            );
        }
    }

    fn render_app_ico() -> Result<Vec<u8>, String> {
        let mark = resvg::usvg::Tree::from_data(SPIRIT_MARK_SVG, &resvg::usvg::Options::default())
            .map_err(|error| format!("parse spirit-mark.svg: {error}"))?;
        let symbol =
            resvg::usvg::Tree::from_data(SPIRIT_SYMBOL_SVG, &resvg::usvg::Options::default())
                .map_err(|error| format!("parse spirit-symbol.svg: {error}"))?;
        let mut frames = Vec::with_capacity(APP_ICO_SIZES.len());
        for side in APP_ICO_SIZES {
            let tree = if side <= SYMBOL_MAX_SIDE {
                &symbol
            } else {
                &mark
            };
            frames.push((side, render_png(tree, side)?));
        }
        encode_ico(&frames)
    }

    fn render_png(tree: &resvg::usvg::Tree, side: u16) -> Result<Vec<u8>, String> {
        let mut pixmap = resvg::tiny_skia::Pixmap::new(u32::from(side), u32::from(side))
            .ok_or_else(|| format!("invalid icon dimension {side}"))?;
        let scale = f32::from(side) / tree.size().width();
        resvg::render(
            tree,
            resvg::tiny_skia::Transform::from_scale(scale, scale),
            &mut pixmap.as_mut(),
        );
        pixmap
            .encode_png()
            .map_err(|error| format!("encode PNG frame {side}: {error}"))
    }

    fn locate_rc(sdk_arches: &[&str]) -> PathBuf {
        // Packaging has already selected a complete host toolset. Standalone Cargo
        // builds only need rc.exe and must keep working with a partial SDK.
        if let Some(bin) = env::var_os("WINDSHARE_WINDOWS_SDK_BIN") {
            return PathBuf::from(bin).join("rc.exe");
        }
        if let Ok(sdk_dir) = env::var("WindowsSdkDir") {
            if let Ok(sdk_version) = env::var("WindowsSDKVersion") {
                for sdk_arch in sdk_arches {
                    let candidate = Path::new(&sdk_dir)
                        .join("bin")
                        .join(sdk_version.trim_end_matches(['\\', '/']))
                        .join(sdk_arch)
                        .join("rc.exe");
                    if candidate.is_file() {
                        return candidate;
                    }
                }
            }
            if let Some(found) = find_sdk_rc_in_dir(&Path::new(&sdk_dir).join("bin"), sdk_arches) {
                return found;
            }
        }
        if let Ok(program_files_x86) = env::var("ProgramFiles(x86)") {
            let kits_bin = Path::new(&program_files_x86)
                .join("Windows Kits")
                .join("10")
                .join("bin");
            if let Some(found) = find_sdk_rc_in_dir(&kits_bin, sdk_arches) {
                return found;
            }
        }
        PathBuf::from("rc.exe")
    }

    fn compile_rc(out_dir: &Path, res_path: &Path, sdk_arches: &[&str]) {
        let rc_tool = locate_rc(sdk_arches);
        let output = Command::new(&rc_tool)
            .current_dir(out_dir)
            .args(["/nologo", "/fo"])
            .arg(res_path)
            .arg(RC_FILENAME)
            .output()
            .unwrap_or_else(|error| {
                panic!(
                    "Failed to run Windows Resource Compiler ({}): {error}. \
                     Install the Windows 10/11 SDK.",
                    rc_tool.display()
                )
            });
        assert!(
            output.status.success(),
            "rc.exe failed (status {}): stdout={} stderr={}",
            output.status,
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        );
    }
}

fn main() {
    // Only embed MSVC Win32 `.res` resources when targeting Windows MSVC on a Windows host.
    #[cfg(target_os = "windows")]
    if std::env::var("CARGO_CFG_TARGET_OS").as_deref() == Ok("windows")
        && std::env::var("CARGO_CFG_TARGET_ENV").as_deref() == Ok("msvc")
    {
        windows_resources::embed();
    }
}
