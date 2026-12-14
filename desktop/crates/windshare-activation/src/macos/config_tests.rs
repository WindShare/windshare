use super::*;
use std::fs;

fn requested(path: &Path, cwd: &Path) -> ConfigRequirement {
    ConfigRequirement::from_env(Some(path.as_os_str().to_owned()), || Ok(cwd.to_owned())).unwrap()
}

#[test]
fn reuse_skips_lookup_and_empty_keeps_host_diagnostics() {
    let reuse = ConfigRequirement::from_env(None, || panic!("no cwd required")).unwrap();
    assert_eq!(
        reuse.verify_with(|| panic!("no owner lookup"), || panic!()),
        Ok(())
    );

    let empty = ConfigRequirement::from_env(Some(OsString::new()), || panic!()).unwrap();
    assert_eq!(
        empty.verify_with(|| Ok(reuse), || panic!()),
        Err(ConfigConflict::Empty)
    );
    assert_eq!(empty.verify_with(|| Ok(empty.clone()), || panic!()), Ok(()));
}

#[test]
fn identity_uses_caller_directory_and_survives_creation_and_replacement() {
    let dir = tempfile::tempdir().unwrap();
    let root = dir.path();
    let child = root.join("child");
    fs::create_dir(&child).unwrap();
    let file = root.join("设置.json");
    let expected = requested(&file, &child);
    assert_eq!(requested(Path::new("../设置.json"), &child), expected);
    assert_eq!(requested(Path::new("./设置.json"), root), expected);
    assert_ne!(requested(Path::new("./设置.json"), &child), expected);
    fs::write(&file, b"original").unwrap();
    for invalid in ["设置.json/", "设置.json/."] {
        assert_ne!(requested(Path::new(invalid), root), expected);
    }
    assert_eq!(requested(&file, root), expected);
    assert_eq!(
        expected.verify_with(|| Ok(requested(&file, root)), || panic!()),
        Ok(())
    );
    let replacement = root.join("staged");
    fs::write(&replacement, b"replacement").unwrap();
    fs::rename(replacement, &file).unwrap();
    assert_eq!(requested(&file, root), expected);

    let alias = root.join("other.json");
    fs::hard_link(&file, &alias).unwrap();
    let other = requested(&alias, root);
    assert_eq!(
        expected.verify_with(|| Ok(other), || panic!()),
        Err(ConfigConflict::Different)
    );
}

#[test]
fn explicit_default_requires_the_file_even_if_the_owner_allows_missing_settings() {
    let home = tempfile::tempdir().unwrap();
    let file = home.path().join(DEFAULT_CONFIG);
    fs::create_dir_all(file.parent().unwrap()).unwrap();
    let explicit = requested(&file, home.path());
    let verify = || {
        explicit.verify_with(
            || Ok(ConfigRequirement::Unspecified),
            || Some(home.path().into()),
        )
    };
    assert_eq!(verify(), Err(ConfigConflict::Missing));
    fs::write(&file, b"").unwrap();
    assert_eq!(verify(), Ok(()));
    assert_eq!(
        explicit.verify_with(|| Ok(ConfigRequirement::Unspecified), || None),
        Err(ConfigConflict::Unavailable)
    );
}

#[cfg(unix)]
#[test]
fn directory_symlinks_preserve_sidecars_but_file_symlinks_do_not() {
    use std::os::unix::fs::symlink;
    let root = tempfile::tempdir().unwrap();
    let real = root.path().join("real");
    fs::create_dir(&real).unwrap();
    let settings = real.join("config.json");
    fs::write(&settings, b"").unwrap();
    symlink(&real, root.path().join("alias")).unwrap();
    symlink(&settings, real.join("linked.json")).unwrap();
    let expected = requested(&settings, root.path());
    assert_eq!(
        requested(Path::new("alias/config.json"), root.path()),
        expected
    );
    assert_ne!(
        requested(Path::new("real/linked.json"), root.path()),
        expected
    );
}
