use std::process::Command;

/// Go treats an absent or empty `GOFLAGS` as falling back to persisted `GOENV`.
/// A whitespace-only list overrides persisted flags for helper invocations
/// without disabling `GOENV` proxy, cache, or compiler settings.
pub const NO_GO_FLAGS: &str = " ";

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct HostGoTarget {
    pub library_name: &'static str,
    pub goos: &'static str,
    pub goarch: Option<&'static str>,
}

impl HostGoTarget {
    pub fn from_cargo(
        target_os: &str,
        target_arch: &str,
        target_endian: Option<&str>,
    ) -> Option<Self> {
        let (library_name, goos) = match target_os {
            "windows" => ("windshare_host.dll", "windows"),
            "macos" => ("libwindshare_host.dylib", "darwin"),
            "linux" => ("libwindshare_host.so", "linux"),
            _ => return None,
        };
        let goarch = match target_arch {
            "x86_64" => Some("amd64"),
            "aarch64" => Some("arm64"),
            "x86" => Some("386"),
            "arm" => Some("arm"),
            "riscv64" => Some("riscv64"),
            "loongarch64" => Some("loong64"),
            "s390x" => Some("s390x"),
            "powerpc64" => match target_endian {
                Some("big") => Some("ppc64"),
                Some("little") => Some("ppc64le"),
                _ => None,
            },
            _ => None,
        };
        Some(Self {
            library_name,
            goos,
            goarch,
        })
    }

    pub fn apply(self, command: &mut Command) {
        command.env("GOOS", self.goos);
        if let Some(goarch) = self.goarch {
            command.env("GOARCH", goarch);
        }
    }
}
