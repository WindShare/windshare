use super::*;

const MIB: u64 = 1024 * 1024;
const MEMINFO_8_GIB: (&str, &str) = ("/proc/meminfo", "MemTotal:    8388608 kB\nMemFree: 0 kB");
const UNIFIED_LIMIT: &str = "/sys/fs/cgroup/memory.max";
const LEGACY_LIMIT: &str = "/sys/fs/cgroup/memory/memory.limit_in_bytes";

#[test]
fn pairing_uses_only_headroom_after_the_relay_and_http_reservations() {
    let capacity = CapacityDefaults {
        public_connections: 512,
    };
    assert_eq!(capacity.pairing_slots(Some(1024), 944), 24);
    assert_eq!(capacity.pairing_slots(Some(1024), 1024), 0);
    assert_eq!(capacity.pairing_slots(None, 944), 256);
}

fn read(files: &[(&str, &str)]) -> Resources {
    linux::read(|path| {
        files.iter().find_map(|(key, value)| {
            (path == std::path::Path::new(key)).then(|| (*value).to_owned())
        })
    })
}

#[test]
fn capacity_tiers_respect_both_memory_and_open_file_headroom() {
    for (memory, open_files, expected) in [
        (None, None, 64),
        (Some(32 * MIB), None, 64),
        (Some(256 * MIB - 1), None, 64),
        (Some(256 * MIB), None, 128),
        (Some(1024 * MIB), None, 512),
        (Some(2048 * MIB), Some(1024), 512),
        (Some(8192 * MIB), Some(8192), 4096),
        (Some(u64::MAX), Some(u64::MAX), 4096),
    ] {
        let profile = CapacityDefaults::from_resources(Resources {
            memory_bytes: memory,
            open_files,
        });
        assert_eq!(profile.public_connections, expected);
    }
}

#[test]
fn linux_limits_include_ancestors_and_legacy_or_namespaced_container_roots() {
    let nested = read(&[
        MEMINFO_8_GIB,
        ("/proc/self/cgroup", "0::/system.slice/relay.service"),
        (
            "/sys/fs/cgroup/system.slice/relay.service/memory.max",
            "max\n",
        ),
        ("/sys/fs/cgroup/system.slice/memory.max", "536870912\n"),
        ("/sys/fs/cgroup/memory.max", "1073741824"),
        (
            "/proc/self/limits",
            "Max open files        1024    4096    files",
        ),
    ]);
    assert_eq!(nested.memory_bytes, Some(512 * MIB));
    assert_eq!(nested.open_files, Some(1024));

    let legacy = read(&[
        MEMINFO_8_GIB,
        (
            "/proc/self/cgroup",
            "2:cpu:/wrong\n1:memory,cpuacct:/docker/a",
        ),
        (
            "/sys/fs/cgroup/memory/docker/a/memory.limit_in_bytes",
            "268435456",
        ),
        (LEGACY_LIMIT, "9223372036854771712"),
    ]);
    assert_eq!(legacy.memory_bytes, Some(256 * MIB));
    let root = read(&[
        MEMINFO_8_GIB,
        ("/proc/self/cgroup", "0::/"),
        (UNIFIED_LIMIT, "134217728"),
    ]);
    assert_eq!(root.memory_bytes, Some(128 * MIB));
    assert_eq!(
        read(&[MEMINFO_8_GIB, (UNIFIED_LIMIT, "max")]).memory_bytes,
        Some(8192 * MIB)
    );
    assert_eq!(read(&[]).memory_bytes, None);
}

#[test]
fn linux_cgroup_limits_distinguish_invalid_text_from_zero() {
    const ABOVE_U64_MAX: &str = "18446744073709551616";
    for path in [UNIFIED_LIMIT, LEGACY_LIMIT] {
        for invalid in [
            "-1\n",
            "",
            "   \n",
            "unlimited",
            "not-a-number",
            ABOVE_U64_MAX,
        ] {
            let host = read(&[MEMINFO_8_GIB, (path, invalid)]);
            assert_eq!(host.memory_bytes, Some(8192 * MIB), "{path}: {invalid:?}");
            assert_eq!(
                CapacityDefaults::from_resources(host).public_connections,
                4096
            );
        }

        let zero = read(&[MEMINFO_8_GIB, (path, "0\n")]);
        assert_eq!(zero.memory_bytes, Some(0), "{path}");
        assert_eq!(
            CapacityDefaults::from_resources(zero).public_connections,
            64
        );
    }
}

#[test]
fn linux_malformed_limit_preserves_other_capacity_bounds() {
    let invalid = (UNIFIED_LIMIT, "");
    let legacy = (LEGACY_LIMIT, "268435456");
    let files = ("/proc/self/limits", "Max open files 1024 8192 files");
    for (probes, expected) in [
        (&[MEMINFO_8_GIB, invalid, legacy][..], 128),
        (&[MEMINFO_8_GIB, invalid, files], 512),
        (&[invalid, files], 64),
    ] {
        let profile = CapacityDefaults::from_resources(read(probes));
        assert_eq!(profile.public_connections, expected, "{probes:?}");
    }
}

#[test]
fn linux_cgroup_limits_keep_the_strictest_valid_ancestor_or_child() {
    for (child, parent, expected) in [
        ("invalid", "1073741824", 1024 * MIB),
        ("268435456", "invalid", 256 * MIB),
        ("0", "1073741824", 0),
        ("invalid", "0", 0),
    ] {
        let resources = read(&[
            MEMINFO_8_GIB,
            ("/proc/self/cgroup", "0::/system.slice/relay.service"),
            (
                "/sys/fs/cgroup/system.slice/relay.service/memory.max",
                child,
            ),
            ("/sys/fs/cgroup/system.slice/memory.max", parent),
        ]);
        assert_eq!(resources.memory_bytes, Some(expected), "{child} / {parent}");
    }
}
