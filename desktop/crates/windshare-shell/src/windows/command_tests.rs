use super::*;

#[test]
fn com_string_preserves_unpaired_surrogates_in_native_paths() {
    let units = [0x0041, 0xd800, 0x0042];
    let resource = duplicate(OsString::from_wide(&units)).unwrap();
    // SAFETY: SHStrDupW returns a terminated string owned by the COM caller.
    let actual = unsafe {
        let copy = resource.as_wide().to_vec();
        CoTaskMemFree(Some(resource.0.cast()));
        copy
    };
    assert_eq!(actual, units);
}
