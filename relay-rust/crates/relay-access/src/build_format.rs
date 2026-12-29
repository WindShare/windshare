pub const COMMIT_HEX_LEN: usize = 40;
pub const MAX_RELEASE_LEN: usize = 64;

pub fn is_valid_commit(value: &str) -> bool {
    value.len() == COMMIT_HEX_LEN && is_lower_hex(value)
}

pub fn is_lower_hex(value: &str) -> bool {
    value
        .bytes()
        .all(|byte| byte.is_ascii_digit() || matches!(byte, b'a'..=b'f'))
}

pub fn is_valid_release(value: &str) -> bool {
    if value.len() > MAX_RELEASE_LEN {
        return false;
    }
    let Some(rest) = value.strip_prefix('v') else {
        return false;
    };
    let mut parts = rest.split('.');
    let Some(major) = parts.next() else {
        return false;
    };
    let Some(minor) = parts.next() else {
        return false;
    };
    let Some(patch) = parts.next() else {
        return false;
    };
    parts.next().is_none() && [major, minor, patch].into_iter().all(is_canonical_u64)
}

fn is_canonical_u64(part: &str) -> bool {
    !part.is_empty()
        && part.bytes().all(|byte| byte.is_ascii_digit())
        && (part == "0" || !part.starts_with('0'))
        && part.parse::<u64>().is_ok()
}
