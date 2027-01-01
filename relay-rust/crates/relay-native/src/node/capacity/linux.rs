use super::Resources;
use std::path::{Component, Path};

const UNIFIED: &str = "/sys/fs/cgroup";
const LEGACY: &str = "/sys/fs/cgroup/memory";
const KIB: u64 = 1_024;

pub(super) fn read(file: impl Fn(&Path) -> Option<String>) -> Resources {
    let mut memory_bytes = file(Path::new("/proc/meminfo")).and_then(|info| {
        let mut total = info
            .lines()
            .find_map(|line| line.strip_prefix("MemTotal:"))?
            .split_whitespace();
        let kib = total.next()?.parse::<u64>().ok()?;
        (total.next()? == "kB").then_some(kib)?.checked_mul(KIB)
    });
    let membership = file(Path::new("/proc/self/cgroup")).unwrap_or_default();
    for (controller, mount, name) in [
        ("", UNIFIED, "memory.max"),
        ("memory", LEGACY, "memory.limit_in_bytes"),
    ] {
        // Docker often exposes just the container root. A systemd service can
        // instead inherit a stricter parent slice above its own unlimited group.
        let relative = group_path(&membership, controller).unwrap_or_else(|| Path::new(""));
        for group in relative.ancestors() {
            let path = Path::new(mount).join(group).join(name);
            let Some(value) = file(&path) else {
                continue;
            };
            let text = value.trim();
            if text == "max" {
                continue;
            }
            // A zero-byte limit must still win over a more permissive parent.
            match text.parse::<u64>() {
                Ok(limit) => memory_bytes = memory_bytes.map(|total| total.min(limit)),
                Err(error) => tracing::warn!(
                    event = "relay_cgroup_memory_limit_invalid",
                    path = %path.display(),
                    %error,
                    "Ignoring malformed cgroup memory limit. Check relay_capacity_defaults against the container budget."
                ),
            }
        }
    }
    let open_files = file(Path::new("/proc/self/limits")).and_then(|limits| {
        limits.lines().find_map(|line| {
            let value = line
                .strip_prefix("Max open files")?
                .split_whitespace()
                .next()?;
            value.parse().ok()
        })
    });
    Resources {
        memory_bytes,
        open_files,
    }
}

fn group_path<'a>(membership: &'a str, controller: &str) -> Option<&'a Path> {
    membership.lines().find_map(|line| {
        let mut fields = line.splitn(3, ':');
        fields.next()?;
        if !fields.next()?.split(',').any(|name| name == controller) {
            return None;
        }
        let path = Path::new(fields.next()?.strip_prefix('/')?);
        path.components()
            .all(|part| matches!(part, Component::Normal(_)))
            .then_some(path)
    })
}
