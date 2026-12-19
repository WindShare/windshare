use std::{
    env,
    fmt::Write,
    fs,
    path::{Path, PathBuf},
};

fn edge_limits(output: &Path) {
    // Wrangler owns the window. The binding only reports whether a request was
    // admitted, so the Worker needs the same period for its retry advice.
    println!("cargo:rerun-if-changed=wrangler.toml");
    let config: toml::Table = toml::from_str(
        &fs::read_to_string("wrangler.toml").expect("authority Worker configuration"),
    )
    .expect("valid wrangler.toml");
    let limits = config["ratelimits"].as_array().expect("Worker rate limits");
    let mut bindings = String::new();
    for name in ["REGISTRATION_REQUESTS", "AUTHORITY_BURSTS"] {
        let period = limits
            .iter()
            .find(|limit| limit["name"].as_str() == Some(name))
            .and_then(|limit| limit["simple"]["period"].as_integer())
            .filter(|seconds| *seconds > 0)
            .unwrap_or_else(|| panic!("{name} requires a positive period"));
        writeln!(
            bindings,
            "const {name}: Binding = Binding {{ name: \"{name}\", period: {period} }};"
        )
        .unwrap();
    }
    fs::write(output.join("edge_limits.rs"), bindings).unwrap();
}

fn main() {
    let output = PathBuf::from(env::var_os("OUT_DIR").unwrap());
    // Build scripts run on the host even when targeting the Worker.
    if env::var("CARGO_CFG_TARGET_ARCH").as_deref() == Ok("wasm32") {
        edge_limits(&output);
    }
    // Include removed aliases as well as the release head. The publisher verifies
    // each signature before treating these bytes as permanent bindings.
    // Read CARGO_MANIFEST_DIR at runtime so a build script binary reused across
    // worktrees reads the active checkout.
    let directory = PathBuf::from(env::var_os("CARGO_MANIFEST_DIR").expect("manifest directory"))
        .join("../../../deploy/network/history");
    println!("cargo:rerun-if-changed={}", directory.display());
    let mut paths: Vec<_> = fs::read_dir(directory)
        .expect("directory release history")
        .map(|item| item.expect("history entry").path())
        .filter(|path| path.extension().is_some_and(|ext| ext == "json"))
        .collect();
    paths.sort();
    let files = paths
        .iter()
        .map(|p| {
            format!(
                "include_str!(\"{}\")",
                p.display().to_string().escape_default()
            )
        })
        .collect::<Vec<_>>()
        .join(",");
    fs::write(output.join("directory_history.rs"), format!("&[{files}]")).unwrap();
}
