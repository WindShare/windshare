use super::*;

const MIB: u64 = 1024 * 1024;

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
    let meminfo = ("/proc/meminfo", "MemTotal:    8388608 kB\nMemFree: 0 kB");
    let nested = read(&[
        meminfo,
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
        meminfo,
        (
            "/proc/self/cgroup",
            "2:cpu:/wrong\n1:memory,cpuacct:/docker/a",
        ),
        (
            "/sys/fs/cgroup/memory/docker/a/memory.limit_in_bytes",
            "268435456",
        ),
        (
            "/sys/fs/cgroup/memory/memory.limit_in_bytes",
            "9223372036854771712",
        ),
    ]);
    assert_eq!(legacy.memory_bytes, Some(256 * MIB));
    let root = read(&[
        meminfo,
        ("/proc/self/cgroup", "0::/"),
        ("/sys/fs/cgroup/memory.max", "134217728"),
    ]);
    assert_eq!(root.memory_bytes, Some(128 * MIB));
    assert_eq!(
        read(&[meminfo, ("/sys/fs/cgroup/memory.max", "max")]).memory_bytes,
        Some(8192 * MIB)
    );
    assert_eq!(read(&[]).memory_bytes, None);
}
