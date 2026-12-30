use super::{Language, formatting::sanitize_display_text};
use std::fmt::Write as _;
use windshare_host::{
    ConfigAccessOp, ConfigFailure, ConfigFailureKind, ConfigFailureReason, ConfigPathOrigin,
    Failure, InstallationOffer, Setup, SetupConnectionProblem,
};

#[cfg(test)]
#[path = "config_failure_tests.rs"]
mod tests;

const CONFIG_FILE_ENV: &str = "WINDSHARE_CONFIG_FILE";
const DEFAULT_MAX_CONFIG_KIB: &str = "64";
const MAX_PORT: u16 = 65535;

impl Language {
    fn proxy_guidance(self, failure: &Failure) -> Option<&'static str> {
        let problem = failure.connection_problem.or(match failure.code.as_str() {
            "setup_proxy_auth" => Some(SetupConnectionProblem::ProxyAuth),
            "setup_proxy_config" => Some(SetupConnectionProblem::ProxyConfig),
            "setup_proxy" => Some(SetupConnectionProblem::Proxy),
            _ => None,
        })?;
        let guidance = match (self, problem) {
            (Self::English, SetupConnectionProblem::ProxyAuth) => "Check your proxy credentials.",
            (Self::English, SetupConnectionProblem::ProxyConfig) => {
                "Check the proxy protocol, address and port."
            }
            (Self::English, SetupConnectionProblem::Proxy) => {
                "Check your network and proxy settings."
            }
            (Self::SimplifiedChinese, SetupConnectionProblem::ProxyAuth) => {
                "请检查代理认证方式和账号密码。"
            }
            (Self::SimplifiedChinese, SetupConnectionProblem::ProxyConfig) => {
                "请检查代理协议、地址和端口。"
            }
            (Self::SimplifiedChinese, SetupConnectionProblem::Proxy) => "请检查网络和代理设置。",
            _ => return None,
        };
        Some(guidance)
    }

    fn revocation_pending_message(self, failure: &Failure) -> String {
        let pending = self.text(super::Text::RevocationPending);
        let Some(guidance) = self.proxy_guidance(failure) else {
            return pending.to_owned();
        };
        match self {
            Self::English => format!("{pending} {guidance}"),
            Self::SimplifiedChinese => format!("{pending}{guidance}"),
        }
    }

    pub fn setup_failure_message(self, setup: &Setup, failure: &Failure) -> String {
        // A rejected command can leave the previous setup in the host snapshot.
        let mut message = self.failure_message(failure);
        if let Setup::Failed {
            revocation_pending,
            suggest_access_key,
            interrupted_installation,
            error,
            ..
        } = setup
            && error == failure
        {
            if matches!(
                failure.code.as_str(),
                "setup_settings_changed" | "setup_installation_pending"
            ) {
                match interrupted_installation {
                    Some(InstallationOffer::Replace { .. }) => {
                        self.text(super::Text::RelayProfileChanged)
                            .clone_into(&mut message);
                    }
                    Some(InstallationOffer::Abandon { .. }) => {
                        self.text(super::Text::RelayImportReplaced)
                            .clone_into(&mut message);
                    }
                    Some(InstallationOffer::UnverifiedMount { .. }) => {
                        self.text(super::Text::RelayPairingUnverified)
                            .clone_into(&mut message);
                    }
                    _ => {}
                }
            }
            if *revocation_pending && failure.code != Failure::CODE_SETUP_REVOCATION_PENDING {
                if self == Self::English {
                    if !message.ends_with('.') {
                        message.push('.');
                    }
                    message.push(' ');
                }
                message.push_str(self.text(super::Text::PreviousRevocationPending));
            } else if *suggest_access_key {
                match self {
                    Self::English => {
                        if !message.ends_with('.') {
                            message.push('.');
                        }
                        message
                            .push_str(" You can also add the relay with an existing access key.");
                    }
                    Self::SimplifiedChinese => message.push_str("也可使用已有访问密钥添加中转。"),
                }
            }
        }
        message
    }

    pub fn failure_message(self, failure: &Failure) -> String {
        if let Some(config) = failure.config_failure.as_deref() {
            return self.config_failure_error(config);
        }
        if failure.code == Failure::CODE_SETUP_REVOCATION_PENDING {
            return self.revocation_pending_message(failure);
        }
        if let Some(guidance) = self.proxy_guidance(failure) {
            return match self {
                Self::English => format!("Proxy connection failed. {guidance}"),
                Self::SimplifiedChinese => format!("代理连接失败。{guidance}"),
            };
        }
        if self == Self::SimplifiedChinese {
            match failure.code.as_str() {
                "setup_console_origin" => return "请使用公网 HTTPS 控制台，或与中转同源的局域网控制台。本机回环地址可以使用不同端口，但协议须一致。".into(),
                "setup_console_address" => return "直连控制台时未解析到公网 IP。请检查 DNS 或代理设置。".into(),
                "setup_credential_capacity" => return "此中转的凭据已满，请联系节点所有者或使用其他中转。".into(),
                "setup_account_credential_capacity" => return "此中转的账号设备名额已满。请在节点所有者腾出名额后继续安装，或使用其他中转。".into(),
                "setup_access_denied" => return "中转拒绝了访问。请在控制台确认此设备是否已获授权。".into(),
                "setup_proxy_source" => return "此节点无法识别客户端来源地址，请检查反向代理的来源 IP 请求头配置。".into(),
                "setup_cancellation_unconfirmed" => return "无法确认本地取消结果，请检查中转设置。".into(),
                "setup_settings_changed" => return "分享设置已变更，请重试。".into(),
                "setup_installation_pending" => return "此中转已有待保存的设备凭据。".into(),
                "setup_superseded" => return "原配对已完成、取消或被替换，请核对当前中转设置。".into(),
                "setup_timeout" => return "连接超时，请稍后重试。".into(),
                "setup_dns" => return "无法解析服务地址，请检查地址和 DNS 设置。".into(),
                "setup_refused" => return "服务拒绝连接，请检查服务是否已启动以及端口是否正确。".into(),
                "setup_certificate" => return "无法验证服务的 TLS 证书。".into(),
                "setup_handshake" => return "与服务建立 TLS 连接失败。".into(),
                "setup_interrupted" => return "接收响应时连接中断，请重试。".into(),
                "setup_unreachable" => return "无法连接服务，请检查地址和网络连接。".into(),
                _ => {}
            }
        }
        self.engine_failure_message(failure)
            .unwrap_or_else(|| failure.message.clone())
    }

    pub fn config_failure_error(self, error: &ConfigFailure) -> String {
        if error.kind == ConfigFailureKind::EmptyEnvPath {
            return match self {
                Self::English => format!(
                    "{CONFIG_FILE_ENV} is set but empty. Set it to a configuration file path or unset it, then restart WindShare."
                ),
                Self::SimplifiedChinese => format!(
                    "环境变量 {CONFIG_FILE_ENV} 已设置但为空。请将其指向配置文件路径或取消设置，然后重启 WindShare。"
                ),
            };
        }
        let from_env = error.origin == ConfigPathOrigin::Environment;
        let mut text = self.config_failure_headline(error, from_env);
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
        if let Some(reason) = error.reason
            && let Some(guidance) = self.config_failure_reason_sentence(
                reason,
                error.reason_arg.as_deref().filter(|arg| !arg.is_empty()),
            )
        {
            match self {
                Self::English => {
                    let _ = write!(text, ". {guidance}");
                }
                Self::SimplifiedChinese => {
                    let _ = write!(text, "。{guidance}");
                }
            }
        }
        text
    }

    fn config_failure_headline(self, error: &ConfigFailure, from_env: bool) -> String {
        let mut summary = match error.kind {
            ConfigFailureKind::RepeatedMember => self.repeated_member_summary(error, from_env),
            ConfigFailureKind::Oversized => {
                let limit = error
                    .reason_arg
                    .as_deref()
                    .filter(|value| !value.is_empty())
                    .unwrap_or(DEFAULT_MAX_CONFIG_KIB);
                self.oversized_summary(error.operation, from_env, limit)
            }
            _ => self.config_failure_summary(error.operation, error.kind, from_env),
        };
        if error.kind != ConfigFailureKind::RepeatedMember
            && let Some(field) = error
                .field
                .as_deref()
                .filter(|field| !field.is_empty())
                .map(sanitize_display_text)
        {
            match self {
                Self::English => {
                    let _ = write!(summary, " ({field})");
                }
                Self::SimplifiedChinese => {
                    let _ = write!(summary, "（{field}）");
                }
            }
        }
        summary
    }

    fn oversized_summary(self, op: ConfigAccessOp, from_env: bool, limit: &str) -> String {
        let limit = sanitize_display_text(limit);
        match (self, op, from_env) {
            (Self::English, ConfigAccessOp::Save, true) => {
                format!("Updated configuration exceeds the {limit} KiB limit for {CONFIG_FILE_ENV}")
            }
            (Self::English, ConfigAccessOp::Save, false) => {
                format!("Updated configuration exceeds the {limit} KiB limit")
            }
            (Self::English, ConfigAccessOp::Load, true) => {
                format!("Configuration file from {CONFIG_FILE_ENV} exceeds the {limit} KiB limit")
            }
            (Self::English, ConfigAccessOp::Load, false) => {
                format!("Configuration file exceeds the {limit} KiB limit")
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Save, true) => {
                format!("更新后的配置超过 {limit} KiB 限制（{CONFIG_FILE_ENV}）")
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Save, false) => {
                format!("更新后的配置超过 {limit} KiB 限制")
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Load, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件超过 {limit} KiB 限制")
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Load, false) => {
                format!("配置文件超过 {limit} KiB 限制")
            }
        }
    }

    fn repeated_member_summary(self, error: &ConfigFailure, from_env: bool) -> String {
        let member = error
            .member
            .as_deref()
            .filter(|member| !member.is_empty())
            .map(sanitize_display_text);
        let location = error
            .field
            .as_deref()
            .filter(|field| !field.is_empty())
            .map(sanitize_display_text);
        let case_note = error.reason == Some(ConfigFailureReason::RepeatedCaseInsensitive);
        let mut text = match (self, from_env, member, location) {
            (Self::English, true, Some(member), Some(location)) => format!(
                "Configuration file from {CONFIG_FILE_ENV} contains duplicate key “{member}” in {location}"
            ),
            (Self::English, false, Some(member), Some(location)) => {
                format!("Configuration file contains duplicate key “{member}” in {location}")
            }
            (Self::English, true, Some(member), None) => {
                format!(
                    "Configuration file from {CONFIG_FILE_ENV} contains duplicate key “{member}”"
                )
            }
            (Self::English, false, Some(member), None) => {
                format!("Configuration file contains duplicate key “{member}”")
            }
            (Self::English, true, None, _) => {
                format!("Configuration file from {CONFIG_FILE_ENV} contains duplicate keys")
            }
            (Self::English, false, None, _) => "Configuration file contains duplicate keys".into(),
            (Self::SimplifiedChinese, true, Some(member), Some(location)) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件在 {location} 中包含重复字段“{member}”")
            }
            (Self::SimplifiedChinese, false, Some(member), Some(location)) => {
                format!("配置文件在 {location} 中包含重复字段“{member}”")
            }
            (Self::SimplifiedChinese, true, Some(member), None) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件包含重复字段“{member}”")
            }
            (Self::SimplifiedChinese, false, Some(member), None) => {
                format!("配置文件包含重复字段“{member}”")
            }
            (Self::SimplifiedChinese, true, None, _) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件包含重复字段")
            }
            (Self::SimplifiedChinese, false, None, _) => "配置文件包含重复字段".into(),
        };
        if case_note {
            match self {
                Self::English => text.push_str(" (key names are case-insensitive)"),
                Self::SimplifiedChinese => text.push_str("（字段名不区分大小写）"),
            }
        }
        text
    }

    fn config_failure_summary(
        self,
        op: ConfigAccessOp,
        kind: ConfigFailureKind,
        from_env: bool,
    ) -> String {
        match (self, op, kind, from_env) {
            (Self::English, ConfigAccessOp::Save, ConfigFailureKind::NotFound, true) => {
                format!(
                    "Could not save configuration file to {CONFIG_FILE_ENV} because a required file or folder was not found"
                )
            }
            (Self::English, ConfigAccessOp::Save, ConfigFailureKind::NotFound, false) => {
                "Could not save configuration file because a required file or folder was not found"
                    .into()
            }
            (Self::English, ConfigAccessOp::Load, ConfigFailureKind::NotFound, true) => {
                format!("Configuration file from {CONFIG_FILE_ENV} was not found")
            }
            (Self::English, ConfigAccessOp::Load, ConfigFailureKind::NotFound, false) => {
                "Configuration file was not found".into()
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Save, ConfigFailureKind::NotFound, true) => {
                format!("无法保存 {CONFIG_FILE_ENV} 指定的配置文件，目标路径或目录不存在")
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Save, ConfigFailureKind::NotFound, false) => {
                "无法保存配置文件，目标路径或目录不存在".into()
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Load, ConfigFailureKind::NotFound, true) => {
                format!("找不到 {CONFIG_FILE_ENV} 指定的配置文件")
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Load, ConfigFailureKind::NotFound, false) => {
                "找不到配置文件".into()
            }
            (Self::English, ConfigAccessOp::Save, ConfigFailureKind::PermissionDenied, true) => {
                format!("Permission denied saving configuration file to {CONFIG_FILE_ENV}")
            }
            (Self::English, ConfigAccessOp::Save, ConfigFailureKind::PermissionDenied, false) => {
                "Permission denied saving configuration file".into()
            }
            (Self::English, ConfigAccessOp::Load, ConfigFailureKind::PermissionDenied, true) => {
                format!("Permission denied reading configuration file from {CONFIG_FILE_ENV}")
            }
            (Self::English, ConfigAccessOp::Load, ConfigFailureKind::PermissionDenied, false) => {
                "Permission denied reading configuration file".into()
            }
            (
                Self::SimplifiedChinese,
                ConfigAccessOp::Save,
                ConfigFailureKind::PermissionDenied,
                true,
            ) => format!("没有权限保存 {CONFIG_FILE_ENV} 指定的配置文件"),
            (
                Self::SimplifiedChinese,
                ConfigAccessOp::Save,
                ConfigFailureKind::PermissionDenied,
                false,
            ) => "没有权限保存配置文件".into(),
            (
                Self::SimplifiedChinese,
                ConfigAccessOp::Load,
                ConfigFailureKind::PermissionDenied,
                true,
            ) => format!("没有权限读取 {CONFIG_FILE_ENV} 指定的配置文件"),
            (
                Self::SimplifiedChinese,
                ConfigAccessOp::Load,
                ConfigFailureKind::PermissionDenied,
                false,
            ) => "没有权限读取配置文件".into(),
            (Self::English, _, ConfigFailureKind::ParentNotDirectory, true) => {
                format!("Parent path of {CONFIG_FILE_ENV} is not a directory")
            }
            (Self::English, _, ConfigFailureKind::ParentNotDirectory, false) => {
                "Parent path of the configuration file is not a directory".into()
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::ParentNotDirectory, true) => {
                format!("{CONFIG_FILE_ENV} 的上级路径不是文件夹")
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::ParentNotDirectory, false) => {
                "配置文件的上级路径不是文件夹".into()
            }
            (Self::English, ConfigAccessOp::Save, ConfigFailureKind::NotRegularFile, true) => {
                format!("Cannot save to {CONFIG_FILE_ENV} because it is not a regular file")
            }
            (Self::English, ConfigAccessOp::Save, ConfigFailureKind::NotRegularFile, false) => {
                "Cannot save configuration because the target path is not a regular file".into()
            }
            (Self::English, ConfigAccessOp::Load, ConfigFailureKind::NotRegularFile, true) => {
                format!("Configuration path from {CONFIG_FILE_ENV} must be a regular file")
            }
            (Self::English, ConfigAccessOp::Load, ConfigFailureKind::NotRegularFile, false) => {
                "Configuration path must be a regular file".into()
            }
            (
                Self::SimplifiedChinese,
                ConfigAccessOp::Save,
                ConfigFailureKind::NotRegularFile,
                true,
            ) => format!("无法保存到 {CONFIG_FILE_ENV} 指定的路径，目标必须是常规文件"),
            (
                Self::SimplifiedChinese,
                ConfigAccessOp::Save,
                ConfigFailureKind::NotRegularFile,
                false,
            ) => "无法保存配置，目标路径必须是常规文件".into(),
            (
                Self::SimplifiedChinese,
                ConfigAccessOp::Load,
                ConfigFailureKind::NotRegularFile,
                true,
            ) => format!("{CONFIG_FILE_ENV} 指定的配置路径必须是常规文件"),
            (
                Self::SimplifiedChinese,
                ConfigAccessOp::Load,
                ConfigFailureKind::NotRegularFile,
                false,
            ) => "配置路径必须是常规文件".into(),
            (Self::English, _, ConfigFailureKind::CommitPending, _) => {
                "Settings saved. WindShare will finish updating local records automatically".into()
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::CommitPending, _) => {
                "配置已保存，WindShare 将自动完成本地记录更新".into()
            }
            (Self::English, _, ConfigFailureKind::CommitUnknown, _) => {
                "Could not confirm the save. Check your settings before retrying".into()
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::CommitUnknown, _) => {
                "暂时无法确认保存结果，请检查当前配置后再重试".into()
            }
            (Self::English, _, ConfigFailureKind::CorruptCommit, true) => {
                format!("Pending configuration update from {CONFIG_FILE_ENV} is invalid")
            }
            (Self::English, _, ConfigFailureKind::CorruptCommit, false) => {
                "Pending configuration update state is invalid".into()
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::CorruptCommit, true) => {
                format!("{CONFIG_FILE_ENV} 的待恢复配置状态无效")
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::CorruptCommit, false) => {
                "待恢复的配置更新状态无效".into()
            }
            (Self::English, _, ConfigFailureKind::InvalidRelay, true) => {
                format!("Configuration file from {CONFIG_FILE_ENV} contains an invalid relay URL")
            }
            (Self::English, _, ConfigFailureKind::InvalidRelay, false) => {
                "Configuration file contains an invalid relay URL".into()
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::InvalidRelay, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件包含无效的中转地址")
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::InvalidRelay, false) => {
                "配置文件包含无效的中转地址".into()
            }
            (Self::English, _, ConfigFailureKind::InvalidFrontend, true) => {
                format!(
                    "Configuration file from {CONFIG_FILE_ENV} contains an invalid receiver website URL"
                )
            }
            (Self::English, _, ConfigFailureKind::InvalidFrontend, false) => {
                "Configuration file contains an invalid receiver website URL".into()
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::InvalidFrontend, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件包含无效的接收网页地址")
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::InvalidFrontend, false) => {
                "配置文件包含无效的接收网页地址".into()
            }
            (Self::English, _, ConfigFailureKind::InvalidContent, true) => {
                format!("Configuration file from {CONFIG_FILE_ENV} is invalid")
            }
            (Self::English, _, ConfigFailureKind::InvalidContent, false) => {
                "Configuration file is invalid".into()
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::InvalidContent, true) => {
                format!("{CONFIG_FILE_ENV} 指定的配置文件内容无效")
            }
            (Self::SimplifiedChinese, _, ConfigFailureKind::InvalidContent, false) => {
                "配置文件内容无效".into()
            }
            (Self::English, ConfigAccessOp::Save, _, true) => {
                format!("Could not save configuration file to {CONFIG_FILE_ENV}")
            }
            (Self::English, ConfigAccessOp::Save, _, false) => {
                "Could not save configuration file".into()
            }
            (Self::English, ConfigAccessOp::Load, _, true) => {
                format!("Could not read configuration file from {CONFIG_FILE_ENV}")
            }
            (Self::English, ConfigAccessOp::Load, _, false) => {
                "Could not read configuration file".into()
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Save, _, true) => {
                format!("无法保存 {CONFIG_FILE_ENV} 指定的配置文件")
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Save, _, false) => "无法保存配置文件".into(),
            (Self::SimplifiedChinese, ConfigAccessOp::Load, _, true) => {
                format!("无法读取 {CONFIG_FILE_ENV} 指定的配置文件")
            }
            (Self::SimplifiedChinese, ConfigAccessOp::Load, _, false) => "无法读取配置文件".into(),
        }
    }

    fn config_failure_reason_sentence(
        self,
        reason: ConfigFailureReason,
        arg: Option<&str>,
    ) -> Option<String> {
        let arg = arg.map(sanitize_display_text);
        match (self, reason) {
            (_, ConfigFailureReason::RepeatedCaseInsensitive | ConfigFailureReason::Unknown) => {
                None
            }
            (Self::English, ConfigFailureReason::RelayNumericHost) => Some(arg.map_or_else(
                || "Host ends in a number; use a DNS name or canonical IP address.".into(),
                |host| {
                    format!(
                        "Host “{host}” ends in a number; use a DNS name or canonical IP address."
                    )
                },
            )),
            (Self::SimplifiedChinese, ConfigFailureReason::RelayNumericHost) => {
                Some(arg.map_or_else(
                    || "主机名以数字结尾，请使用域名或标准 IP 地址。".into(),
                    |host| format!("主机名“{host}”以数字结尾，请使用域名或标准 IP 地址。"),
                ))
            }
            (
                Self::English,
                ConfigFailureReason::RelayWhitespace | ConfigFailureReason::FrontendWhitespace,
            ) => Some("Remove whitespace or invisible spacing from the address.".into()),
            (
                Self::SimplifiedChinese,
                ConfigFailureReason::RelayWhitespace | ConfigFailureReason::FrontendWhitespace,
            ) => Some("请移除地址中的空格或不可见空白字符。".into()),
            (
                Self::English,
                ConfigFailureReason::RelayEmptyPort | ConfigFailureReason::FrontendEmptyPort,
            ) => Some("Port cannot be empty; remove the trailing “:” or specify a port.".into()),
            (
                Self::SimplifiedChinese,
                ConfigFailureReason::RelayEmptyPort | ConfigFailureReason::FrontendEmptyPort,
            ) => Some("端口不能为空，请移除末尾的“:”或填写端口号。".into()),
            (Self::English, ConfigFailureReason::RelayUrlFormat) => Some(
                "Use an absolute http, https, ws, or wss URL without credentials or #fragment."
                    .into(),
            ),
            (Self::SimplifiedChinese, ConfigFailureReason::RelayUrlFormat) => {
                Some("请使用不含账号密码和 # 片段的完整 http、https、ws 或 wss 地址。".into())
            }
            (Self::English, ConfigFailureReason::RelayReservedQuery) => Some(
                "Remove the reserved “share_id” query parameter from the relay address.".into(),
            ),
            (Self::SimplifiedChinese, ConfigFailureReason::RelayReservedQuery) => {
                Some("请移除中转地址中保留的“share_id”查询参数。".into())
            }
            (Self::English, ConfigFailureReason::DuplicateRelayIdentity) => {
                Some("Multiple saved relay addresses point to the same relay.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::DuplicateRelayIdentity) => {
                Some("多个已保存的中转地址指向同一个中转。".into())
            }
            (Self::English, ConfigFailureReason::AmbiguousRelayMount) => Some(
                "Confirm the previous address in relay settings or choose another relay.".into(),
            ),
            (Self::SimplifiedChinese, ConfigFailureReason::AmbiguousRelayMount) => Some(
                "请在中转设置中确认原地址，或选择其他中转。".into(),
            ),
            (Self::English, ConfigFailureReason::ActiveRelaySelection) => Some(
                "Use the same URL as the saved relay, including its path and query. Select each relay only once.".into(),
            ),
            (Self::SimplifiedChinese, ConfigFailureReason::ActiveRelaySelection) => {
                Some("请使用与已保存中转一致的地址，包括路径和查询参数。每个中转只能启用一次。".into())
            }
            (Self::English, ConfigFailureReason::TooManyActiveRelays) => {
                Some("Too many active relays are selected.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::TooManyActiveRelays) => {
                Some("启用的中转数量超过上限。".into())
            }
            (Self::English, ConfigFailureReason::FrontendUrlFormat) => Some(
                "Use an absolute http or https URL without credentials, query, or #fragment."
                    .into(),
            ),
            (Self::SimplifiedChinese, ConfigFailureReason::FrontendUrlFormat) => {
                Some("请使用不含账号密码、查询参数和 # 片段的完整 http 或 https 地址。".into())
            }
            (Self::English, ConfigFailureReason::FrontendInvalidHost) => {
                Some("The website host is invalid.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::FrontendInvalidHost) => {
                Some("网页主机名无效。".into())
            }
            (
                Self::English,
                ConfigFailureReason::RelayInvalidPort | ConfigFailureReason::FrontendInvalidPort,
            ) => Some(format!("Port must be between 1 and {MAX_PORT}.")),
            (
                Self::SimplifiedChinese,
                ConfigFailureReason::RelayInvalidPort | ConfigFailureReason::FrontendInvalidPort,
            ) => Some(format!("端口号必须在 1 到 {MAX_PORT} 之间。")),
            (Self::English, ConfigFailureReason::TooManyBootstrapNodes) => {
                Some("Too many bootstrap nodes are configured.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::TooManyBootstrapNodes) => {
                Some("配置的引导节点数量超过上限。".into())
            }
            (Self::English, ConfigFailureReason::InvalidBootstrapNode) => {
                Some("Contains an invalid bootstrap node address.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::InvalidBootstrapNode) => {
                Some("包含无效的引导节点地址。".into())
            }
            (Self::English, ConfigFailureReason::InvalidRelayMetadataUrl) => {
                Some("Contains an invalid relay management or receiver website address.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::InvalidRelayMetadataUrl) => {
                Some("包含无效的中转管理后台或接收网页地址。".into())
            }
            (Self::English, ConfigFailureReason::DiskFull) => Some("Not enough disk space.".into()),
            (Self::SimplifiedChinese, ConfigFailureReason::DiskFull) => {
                Some("磁盘空间不足。".into())
            }
            (Self::English, ConfigFailureReason::ReadOnlyFilesystem) => {
                Some("The disk or folder is read-only.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::ReadOnlyFilesystem) => {
                Some("磁盘或文件夹为只读状态。".into())
            }
            (Self::English, ConfigFailureReason::FileInUse) => {
                Some("The file is currently in use by another program.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::FileInUse) => {
                Some("文件正被其他程序占用。".into())
            }
            (Self::English, ConfigFailureReason::InvalidPath) => {
                Some("The file path is invalid.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::InvalidPath) => {
                Some("文件路径无效。".into())
            }
            (Self::English, ConfigFailureReason::SymlinkLoop) => {
                Some("Too many levels of symbolic links.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::SymlinkLoop) => {
                Some("符号链接存在循环嵌套。".into())
            }
            (Self::English, ConfigFailureReason::StorageUnavailable) => {
                Some("The storage device or network path is unavailable.".into())
            }
            (Self::SimplifiedChinese, ConfigFailureReason::StorageUnavailable) => {
                Some("存储设备或网络路径不可用。".into())
            }
        }
    }
}
