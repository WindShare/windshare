use super::{Language, formatting::sanitize_display_text};
use std::fmt::Write as _;
use windshare_host::{ConfigFailure, ConfigFailureKind, ConfigPathOrigin, Failure};

const CONFIG_FILE_ENV: &str = "WINDSHARE_CONFIG_FILE";
const MAX_CONFIG_KIB: u32 = 64;

impl Language {
    pub fn failure_message(self, failure: &Failure) -> String {
        failure.config_failure.as_deref().map_or_else(
            || failure.message.clone(),
            |config| self.config_failure_error(config),
        )
    }

    pub fn config_failure_error(self, error: &ConfigFailure) -> String {
        if error.kind == ConfigFailureKind::EmptyEnvPath {
            return match self {
                Self::English => format!(
                    "{CONFIG_FILE_ENV} is set but empty. Set it to a configuration file path or unset it to use the default."
                ),
                Self::SimplifiedChinese => format!(
                    "环境变量 {CONFIG_FILE_ENV} 已设置但为空。请将其指向配置文件路径，或取消设置以使用默认配置。"
                ),
            };
        }
        let from_env = error.origin == ConfigPathOrigin::Environment;
        let mut text = self.config_failure_summary(error.kind, from_env);
        if let Some(path) = error
            .path
            .as_deref()
            .filter(|path| !path.is_empty())
            .map(sanitize_display_text)
        {
            match self {
                Self::English => {
                    let _ = write!(text, ": {path}");
                }
                Self::SimplifiedChinese => {
                    let _ = write!(text, "：{path}");
                }
            }
        }
        if let Some(detail) = error
            .detail
            .as_deref()
            .filter(|detail| !detail.is_empty())
            .map(sanitize_display_text)
        {
            match self {
                Self::English => {
                    let _ = write!(text, " ({detail})");
                }
                Self::SimplifiedChinese => {
                    let _ = write!(text, "（{detail}）");
                }
            }
        }
        text
    }

    fn config_failure_summary(self, kind: ConfigFailureKind, from_env: bool) -> String {
        match (self, kind, from_env) {
            (Self::English, ConfigFailureKind::NotFound, true) => {
                format!("Configuration file from {CONFIG_FILE_ENV} was not found")
            }
            (Self::English, ConfigFailureKind::NotFound, false) => {
                "Configuration file was not found".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::NotFound, true) => {
                format!("找不到 {CONFIG_FILE_ENV} 指定的配置文件")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::NotFound, false) => {
                "找不到配置文件".into()
            }
            (Self::English, ConfigFailureKind::PermissionDenied, true) => {
                format!("Permission denied reading configuration file from {CONFIG_FILE_ENV}")
            }
            (Self::English, ConfigFailureKind::PermissionDenied, false) => {
                "Permission denied reading configuration file".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::PermissionDenied, true) => {
                format!("没有权限读取 {CONFIG_FILE_ENV} 指定的配置文件")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::PermissionDenied, false) => {
                "没有权限读取配置文件".into()
            }
            (Self::English, ConfigFailureKind::ParentNotDirectory, true) => {
                format!("Parent path of {CONFIG_FILE_ENV} is not a directory")
            }
            (Self::English, ConfigFailureKind::ParentNotDirectory, false) => {
                "Parent path of the configuration file is not a directory".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::ParentNotDirectory, true) => {
                format!("{CONFIG_FILE_ENV} 的上级路径不是文件夹")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::ParentNotDirectory, false) => {
                "配置文件的上级路径不是文件夹".into()
            }
            (Self::English, ConfigFailureKind::DestinationNotRegular, true) => {
                format!("{CONFIG_FILE_ENV} must point to a regular file")
            }
            (Self::English, ConfigFailureKind::DestinationNotRegular, false) => {
                "Configuration path must be a regular file".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::DestinationNotRegular, true) => {
                format!("{CONFIG_FILE_ENV} 必须指向常规文件")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::DestinationNotRegular, false) => {
                "配置路径必须是常规文件".into()
            }
            (Self::English, ConfigFailureKind::CorruptCommit, true) => {
                format!("Pending configuration update from {CONFIG_FILE_ENV} is invalid")
            }
            (Self::English, ConfigFailureKind::CorruptCommit, false) => {
                "Pending configuration update state is invalid".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::CorruptCommit, true) => {
                format!("{CONFIG_FILE_ENV} 的待恢复配置状态无效")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::CorruptCommit, false) => {
                "待恢复的配置更新状态无效".into()
            }
            (Self::English, ConfigFailureKind::Oversized, true) => {
                format!(
                    "Configuration file from {CONFIG_FILE_ENV} exceeds the {MAX_CONFIG_KIB} KiB limit"
                )
            }
            (Self::English, ConfigFailureKind::Oversized, false) => {
                format!("Configuration file exceeds the {MAX_CONFIG_KIB} KiB limit")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::Oversized, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件超过 {MAX_CONFIG_KIB} KiB 限制")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::Oversized, false) => {
                format!("配置文件超过 {MAX_CONFIG_KIB} KiB 限制")
            }
            (Self::English, ConfigFailureKind::RepeatedMember, true) => {
                format!("Configuration file from {CONFIG_FILE_ENV} contains duplicate keys")
            }
            (Self::English, ConfigFailureKind::RepeatedMember, false) => {
                "Configuration file contains duplicate keys".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::RepeatedMember, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件包含重复字段")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::RepeatedMember, false) => {
                "配置文件包含重复字段".into()
            }
            (Self::English, ConfigFailureKind::InvalidRelay, true) => {
                format!("Configuration file from {CONFIG_FILE_ENV} contains an invalid relay URL")
            }
            (Self::English, ConfigFailureKind::InvalidRelay, false) => {
                "Configuration file contains an invalid relay URL".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::InvalidRelay, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件包含无效的中转地址")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::InvalidRelay, false) => {
                "配置文件包含无效的中转地址".into()
            }
            (Self::English, ConfigFailureKind::InvalidFrontend, true) => {
                format!(
                    "Configuration file from {CONFIG_FILE_ENV} contains an invalid receiver website URL"
                )
            }
            (Self::English, ConfigFailureKind::InvalidFrontend, false) => {
                "Configuration file contains an invalid receiver website URL".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::InvalidFrontend, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件包含无效的接收网页地址")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::InvalidFrontend, false) => {
                "配置文件包含无效的接收网页地址".into()
            }
            (Self::English, ConfigFailureKind::InvalidContent, true) => {
                format!("Configuration file from {CONFIG_FILE_ENV} is invalid")
            }
            (Self::English, ConfigFailureKind::InvalidContent, false) => {
                "Configuration file is invalid".into()
            }
            (Self::SimplifiedChinese, ConfigFailureKind::InvalidContent, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件内容无效")
            }
            (Self::SimplifiedChinese, ConfigFailureKind::InvalidContent, false) => {
                "配置文件内容无效".into()
            }
            (
                Self::English,
                ConfigFailureKind::Unreadable | ConfigFailureKind::EmptyEnvPath,
                true,
            ) => {
                format!("Could not read configuration file from {CONFIG_FILE_ENV}")
            }
            (
                Self::English,
                ConfigFailureKind::Unreadable | ConfigFailureKind::EmptyEnvPath,
                false,
            ) => "Could not read configuration file".into(),
            (
                Self::SimplifiedChinese,
                ConfigFailureKind::Unreadable | ConfigFailureKind::EmptyEnvPath,
                true,
            ) => format!("无法读取 {CONFIG_FILE_ENV} 指定的配置文件"),
            (
                Self::SimplifiedChinese,
                ConfigFailureKind::Unreadable | ConfigFailureKind::EmptyEnvPath,
                false,
            ) => "无法读取配置文件".into(),
        }
    }
}
