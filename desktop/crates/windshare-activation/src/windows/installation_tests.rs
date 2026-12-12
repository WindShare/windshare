use super::*;

#[test]
fn loaded_extension_follows_the_publication_even_after_retirement() {
    let root = tempfile::tempdir().unwrap();
    let old = "1.0.0.0-123-classic";
    let new = "1.0.0.0-456-classic";
    let module = root
        .path()
        .join(VERSIONS)
        .join(old)
        .join("windshare_shell.dll");
    for generation in [old, new] {
        fs::write(root.path().join(ACTIVE), generation).unwrap();
        assert_eq!(
            shell_payload(&module).unwrap(),
            root.path().join(VERSIONS).join(generation)
        );
    }
    fs::remove_file(root.path().join(ACTIVE)).unwrap();
    assert!(shell_payload(&module).is_err());
}

#[test]
fn selector_only_accepts_a_single_installed_generation() {
    for invalid in [
        "",
        "..",
        "1.0.0.0-1-classic/..",
        "1.0.0.0-1-msix:stream",
        "9.9.9.9-1-none-extra",
        r"C:\other",
        "1.0.0.0-1-manifest\n",
    ] {
        assert!(!valid_generation(invalid), "{invalid:?}");
    }
}
