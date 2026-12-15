pub(super) use super::display_text::sanitize_display_text;
use super::{
    Language, Text,
    display_text::{
        distinguishing_display_names, filesystem_root_display_label,
        invalid_catalog_item_display_name, item_display_name, sanitize_invalid_catalog_name,
    },
};
use crate::model::ShareError;
use std::{borrow::Cow, fmt::Write as _, time::Duration};

#[cfg(test)]
#[path = "formatting_tests.rs"]
mod tests;

const MAX_OMISSION_PREVIEW_ITEMS: usize = 2;
const SECONDS_PER_MINUTE: u64 = 60;
const SECONDS_PER_HOUR: u64 = 60 * SECONDS_PER_MINUTE;
const SECONDS_PER_DAY: u64 = 24 * SECONDS_PER_HOUR;

fn path_limit(sample: &windshare_host::SourceOmission) -> bool {
    matches!(
        sample.reason.as_str(),
        "path_too_deep" | "path_too_long" | "native_path_too_long"
    )
}

// Keep the first examples stable, but reserve a visible example for the
// shorter-path suggestion even when a later directory triggered it.
fn omission_preview(
    samples: &[windshare_host::SourceOmission],
) -> Vec<&windshare_host::SourceOmission> {
    let mut preview: Vec<_> = samples.iter().take(MAX_OMISSION_PREVIEW_ITEMS).collect();
    if !preview.iter().any(|sample| path_limit(sample))
        && let Some(path) = samples
            .iter()
            .skip(MAX_OMISSION_PREVIEW_ITEMS)
            .find(|sample| path_limit(sample))
    {
        preview[MAX_OMISSION_PREVIEW_ITEMS - 1] = path;
    }
    preview
}

impl Language {
    pub fn share_error(self, error: &ShareError) -> String {
        match error {
            ShareError::CloudPlaceholder { path } => self.cloud_placeholder_error(path.as_deref()),
            ShareError::SourceUnsupported { path } => {
                self.source_unsupported_error(path.as_deref())
            }
            ShareError::SourceMissing { path } => self.source_missing_error(path.as_deref()),
            ShareError::SourceAccessDenied { path } => {
                self.source_access_denied_error(path.as_deref())
            }
            ShareError::SourceChanged { path } => self.source_changed_error(path.as_deref()),
            ShareError::SourceUnavailable { path } => {
                self.source_unavailable_error(path.as_deref())
            }
            ShareError::SourceInvalidName { path, detail } => {
                self.source_invalid_name_error(path.as_deref(), detail.as_ref())
            }
            ShareError::SourceFilesystemRoot { path } => {
                self.source_filesystem_root_error(path.as_deref())
            }
            ShareError::SelectionCollision {
                first_path,
                second_path,
            } => self.selection_collision_error(first_path, second_path),
            ShareError::RelayAnonymousDisallowed { has_account } => self
                .text(if *has_account {
                    Text::RelayAccountVerificationRequired
                } else {
                    Text::RelayAnonymousDisallowed
                })
                .into(),
            ShareError::Config(config) => self.config_failure_error(config),
            ShareError::Message(message) => message.clone(),
        }
    }

    fn selection_collision_error(self, first_path: &str, second_path: &str) -> String {
        match (self, distinguishing_display_names(first_path, second_path)) {
            (Self::English, Some((first, second))) => format!(
                "“{first}” and “{second}” have conflicting names. Rename one item or remove a duplicate before sharing."
            ),
            (Self::English, None) => {
                "Selected items have conflicting names. Rename one item or remove a duplicate before sharing."
                    .into()
            }
            (Self::SimplifiedChinese, Some((first, second))) => format!(
                "“{first}”与“{second}”名称冲突。请重命名其中一项或移除重复项后再分享。"
            ),
            (Self::SimplifiedChinese, None) => {
                "所选项目存在名称冲突。请重命名其中一项或移除重复项后再分享。".into()
            }
        }
    }

    fn cloud_placeholder_error(self, path: Option<&str>) -> String {
        match (self, path.and_then(item_display_name)) {
            (Self::English, Some(name)) => format!(
                "“{name}” isn’t fully downloaded on this device. Make it available on this device, then share it again."
            ),
            (Self::English, None) => {
                "This item isn’t fully downloaded on this device. Make it available on this device, then share it again.".into()
            }
            (Self::SimplifiedChinese, Some(name)) => format!(
                "“{name}”尚未完全下载到此设备。请先将其下载到本地，再重新分享。"
            ),
            (Self::SimplifiedChinese, None) => {
                "所选项目尚未完全下载到此设备。请先将其下载到本地，再重新分享。".into()
            }
        }
    }

    fn source_unsupported_error(self, path: Option<&str>) -> String {
        match (self, path.and_then(item_display_name)) {
            (Self::English, Some(name)) => format!(
                "“{name}” can’t be shared safely. Select a regular file or folder on a supported filesystem."
            ),
            (Self::English, None) => {
                "This item can’t be shared safely. Select a regular file or folder on a supported filesystem.".into()
            }
            (Self::SimplifiedChinese, Some(name)) => format!(
                "无法安全分享“{name}”。请选择受支持文件系统上的常规文件或文件夹。"
            ),
            (Self::SimplifiedChinese, None) => {
                "无法安全分享所选项目。请选择受支持文件系统上的常规文件或文件夹。".into()
            }
        }
    }

    fn source_missing_error(self, path: Option<&str>) -> String {
        match (self, path.and_then(item_display_name)) {
            (Self::English, Some(name)) => {
                format!("“{name}” could not be found. Check that it still exists and try again.")
            }
            (Self::English, None) => {
                "The selected item could not be found. Check that it still exists and try again."
                    .into()
            }
            (Self::SimplifiedChinese, Some(name)) => {
                format!("找不到“{name}”。请确认文件或文件夹未被移动或删除后重试。")
            }
            (Self::SimplifiedChinese, None) => {
                "找不到所选项目。请确认文件或文件夹未被移动或删除后重试。".into()
            }
        }
    }

    fn source_access_denied_error(self, path: Option<&str>) -> String {
        match (self, path.and_then(item_display_name)) {
            (Self::English, Some(name)) => {
                format!("Permission denied for “{name}”. Check read permissions and try again.")
            }
            (Self::English, None) => {
                "Permission denied while opening the source. Check read permissions and try again."
                    .into()
            }
            (Self::SimplifiedChinese, Some(name)) => {
                format!("没有权限读取“{name}”。请检查读取权限后重试。")
            }
            (Self::SimplifiedChinese, None) => {
                "没有权限读取所选项目。请检查读取权限后重试。".into()
            }
        }
    }

    fn source_changed_error(self, path: Option<&str>) -> String {
        match (self, path.and_then(item_display_name)) {
            (Self::English, Some(name)) => {
                format!("“{name}” changed while preparing the share. Try sharing it again.")
            }
            (Self::English, None) => "The shared source changed during transfer.".into(),
            (Self::SimplifiedChinese, Some(name)) => {
                format!("准备分享时“{name}”发生了变化，请重新分享。")
            }
            (Self::SimplifiedChinese, None) => "传输过程中源文件发生了变化。".into(),
        }
    }

    fn source_unavailable_error(self, path: Option<&str>) -> String {
        match (self, path.and_then(item_display_name)) {
            (Self::English, Some(name)) => format!(
                "“{name}” is currently unavailable. Check that it isn’t locked or offline, then try again."
            ),
            (Self::English, None) => {
                "The source is currently unavailable. Check that it is accessible, then try again."
                    .into()
            }
            (Self::SimplifiedChinese, Some(name)) => {
                format!("暂时无法读取“{name}”。请确认文件未被占用且可访问后重试。")
            }
            (Self::SimplifiedChinese, None) => {
                "暂时无法读取所选项目。请确认文件未被占用且可访问后重试。".into()
            }
        }
    }

    fn source_invalid_name_error(
        self,
        path: Option<&str>,
        detail: Option<&windshare_host::SourceInvalidName>,
    ) -> String {
        use windshare_host::SourceInvalidName;

        let backslash_may_be_in_name = matches!(detail, Some(SourceInvalidName::PathSeparator));
        let name =
            path.and_then(|path| invalid_catalog_item_display_name(path, backslash_may_be_in_name));
        if matches!(detail, Some(SourceInvalidName::EmptyOrRelative)) {
            return match self {
                Self::English => {
                    "This item doesn’t have a shareable name. Select a named file or folder.".into()
                }
                Self::SimplifiedChinese => {
                    "所选项目没有可用于分享的名称。请选择具体的文件或文件夹。".into()
                }
            };
        }
        let subject = match (self, name) {
            (Self::English, Some(name)) => format!("The name “{name}”"),
            (Self::English, None) => "This item’s name".into(),
            (Self::SimplifiedChinese, Some(name)) => format!("名称“{name}”"),
            (Self::SimplifiedChinese, None) => "所选项目的名称".into(),
        };
        let predicate = self.invalid_name_predicate(detail);
        match self {
            Self::English => format!("{subject} {predicate}"),
            Self::SimplifiedChinese => format!("{subject}{predicate}"),
        }
    }

    fn invalid_name_predicate(
        self,
        detail: Option<&windshare_host::SourceInvalidName>,
    ) -> Cow<'static, str> {
        use windshare_host::SourceInvalidName;

        match (self, detail) {
            (
                Self::English,
                Some(SourceInvalidName::ControlOrFormat {
                    code_point: Some(cp),
                }),
            ) if !cp.is_empty() => Cow::Owned(format!(
                "contains an unsupported hidden or control character ({}). Rename it, then share it again.",
                sanitize_display_text(cp)
            )),
            (Self::English, Some(SourceInvalidName::ControlOrFormat { .. })) => Cow::Borrowed(
                "contains an unsupported hidden or control character. Rename it, then share it again.",
            ),
            (Self::English, Some(SourceInvalidName::PathSeparator)) => {
                Cow::Borrowed("contains a slash or backslash. Rename it, then share it again.")
            }
            (Self::English, Some(SourceInvalidName::InvalidUtf8)) => {
                Cow::Borrowed("uses an invalid text encoding. Rename it, then share it again.")
            }
            (Self::English, Some(SourceInvalidName::TooLong)) => {
                Cow::Borrowed("is too long to share. Shorten it, then share it again.")
            }
            (Self::English, _) => {
                Cow::Borrowed("can’t be used in a share. Rename it, then share it again.")
            }
            (
                Self::SimplifiedChinese,
                Some(SourceInvalidName::ControlOrFormat {
                    code_point: Some(cp),
                }),
            ) if !cp.is_empty() => Cow::Owned(format!(
                "包含不支持的隐藏字符或控制字符（{}）。请重命名后再分享。",
                sanitize_display_text(cp)
            )),
            (Self::SimplifiedChinese, Some(SourceInvalidName::ControlOrFormat { .. })) => {
                Cow::Borrowed("包含不支持的隐藏字符或控制字符。请重命名后再分享。")
            }
            (Self::SimplifiedChinese, Some(SourceInvalidName::PathSeparator)) => {
                Cow::Borrowed("包含斜杠或反斜杠。请重命名后再分享。")
            }
            (Self::SimplifiedChinese, Some(SourceInvalidName::InvalidUtf8)) => {
                Cow::Borrowed("包含无效的文本编码。请重命名后再分享。")
            }
            (Self::SimplifiedChinese, Some(SourceInvalidName::TooLong)) => {
                Cow::Borrowed("过长，无法分享。请缩短名称后再试。")
            }
            (Self::SimplifiedChinese, _) => Cow::Borrowed("无法用于分享。请重命名后再分享。"),
        }
    }

    fn source_filesystem_root_error(self, path: Option<&str>) -> String {
        match (self, path.and_then(filesystem_root_display_label)) {
            (Self::English, Some(root)) => format!(
                "“{root}” is a drive or filesystem root and can’t be shared directly. Select a file or folder inside it."
            ),
            (Self::English, None) => {
                "A filesystem or drive root can’t be shared directly. Select a file or folder inside it.".into()
            }
            (Self::SimplifiedChinese, Some(root)) => {
                format!("无法直接分享根目录“{root}”。请选择其中的文件或文件夹。")
            }
            (Self::SimplifiedChinese, None) => {
                "无法直接分享磁盘或文件系统根目录。请选择其中的文件或文件夹。".into()
            }
        }
    }

    pub fn source_omissions_notice(self, omissions: &windshare_host::SourceOmissions) -> String {
        let count = omissions.count;
        let header = match self {
            Self::English => format!(
                "{count} {} skipped so far",
                if count == 1 { "item" } else { "items" }
            ),
            Self::SimplifiedChinese => format!("目前已跳过 {count} 项"),
        };
        if omissions.samples.is_empty() {
            return header;
        }
        let separator = match self {
            Self::English => ", ",
            Self::SimplifiedChinese => "、",
        };
        let preview = omission_preview(&omissions.samples);
        let examples: Vec<String> = preview
            .iter()
            .map(|sample| {
                let name = if sample.reason == "unrepresentable_name" {
                    sanitize_invalid_catalog_name(&sample.name)
                } else {
                    sanitize_display_text(&sample.name)
                };
                let name = if sample.parent_hint.is_empty() {
                    name
                } else {
                    let parent = sanitize_display_text(&sample.parent_hint);
                    Cow::Owned(format!("{parent}/{name}"))
                };
                let reason = self.omission_reason_label(&sample.reason);
                match self {
                    Self::English => format!("{name} ({reason})"),
                    Self::SimplifiedChinese => format!("{name}（{reason}）"),
                }
            })
            .collect();
        let shown = u64::try_from(examples.len()).unwrap_or(u64::MAX);
        let remaining = count.saturating_sub(shown);
        let mut notice = format!("{header} · {}", examples.join(separator));
        if remaining > 0 {
            match self {
                Self::English => {
                    let _ = write!(notice, ", +{remaining} more");
                }
                Self::SimplifiedChinese => notice.push('等'),
            }
        }
        if preview.iter().any(|sample| path_limit(sample)) {
            notice.push_str(match self {
                Self::English => ". For long or deep paths, share the item or its parent directly.",
                Self::SimplifiedChinese => {
                    "。路径过长或层级过深时，可单独分享该项目或其上级文件夹。"
                }
            });
        }
        notice
    }

    fn omission_reason_label(self, reason: &str) -> &'static str {
        match (self, reason) {
            (Self::English, "cloud_placeholder") => "cloud-only",
            (Self::SimplifiedChinese, "cloud_placeholder") => "仅存云端",
            (Self::English, "symbolic_link") => "symbolic link",
            (Self::SimplifiedChinese, "symbolic_link") => "符号链接",
            (Self::English, "reparse_point") => "reparse point",
            (Self::SimplifiedChinese, "reparse_point") => "重解析点",
            (Self::English, "special_file") => "special file",
            (Self::SimplifiedChinese, "special_file") => "特殊文件",
            (Self::English, "unrepresentable_name") => "unsupported name",
            (Self::SimplifiedChinese, "unrepresentable_name") => "名称不受支持",
            (Self::English, "name_collision") => "name conflict",
            (Self::SimplifiedChinese, "name_collision") => "名称冲突",
            (Self::English, "path_too_deep") => "nested too deep",
            (Self::SimplifiedChinese, "path_too_deep") => "目录层级过深",
            (Self::English, "path_too_long") => "path too long",
            (Self::SimplifiedChinese, "path_too_long") => "路径过长",
            (Self::English, "native_path_too_long") => "local path too long",
            (Self::SimplifiedChinese, "native_path_too_long") => "本地路径过长",
            (Self::English, "access_denied") => "access denied",
            (Self::SimplifiedChinese, "access_denied") => "无访问权限",
            (Self::English, _) => "unavailable",
            (Self::SimplifiedChinese, _) => "暂不可用",
        }
    }

    pub fn relay_slot_usage(self, enabled: usize, limit: usize) -> String {
        match self {
            Self::English => format!("{enabled} / {limit} enabled"),
            Self::SimplifiedChinese => format!("已启用 {enabled} / {limit}"),
        }
    }

    pub fn nickname_next_change(self, at: &str) -> String {
        match self {
            Self::English => format!("Next nickname change · {at}"),
            Self::SimplifiedChinese => format!("下次可改昵称 · {at}"),
        }
    }

    pub fn code_sent_to(self, email: &str) -> String {
        match self {
            Self::English => format!("Enter the code sent to {email}."),
            Self::SimplifiedChinese => format!("请输入发送到 {email} 的验证码。"),
        }
    }

    pub fn files(self, count: usize) -> String {
        match self {
            Self::English => format!("{count} {}", if count == 1 { "file" } else { "files" }),
            Self::SimplifiedChinese => format!("{count} 个文件"),
        }
    }

    pub fn folders_and_files(self, folders: usize, files: usize) -> String {
        let files = self.files(files);
        match self {
            Self::English => format!(
                "{folders} {} · {files}",
                if folders == 1 { "folder" } else { "folders" }
            ),
            Self::SimplifiedChinese => format!("{folders} 个文件夹 · {files}"),
        }
    }

    pub fn photos(self, count: usize) -> String {
        match self {
            Self::English => format!("{count} {}", if count == 1 { "photo" } else { "photos" }),
            Self::SimplifiedChinese => format!("{count} 张照片"),
        }
    }

    pub fn tracks(self, count: usize) -> String {
        match self {
            Self::English => format!("{count} {}", if count == 1 { "track" } else { "tracks" }),
            Self::SimplifiedChinese => format!("{count} 首音乐"),
        }
    }

    pub fn shares(self, count: usize) -> String {
        match self {
            Self::English => format!("{count} {}", if count == 1 { "share" } else { "shares" }),
            Self::SimplifiedChinese => format!("共 {count} 个分享"),
        }
    }

    pub fn priority_time(self, seconds: u64) -> String {
        let hours = seconds / SECONDS_PER_HOUR;
        let minutes = (seconds % SECONDS_PER_HOUR) / SECONDS_PER_MINUTE;
        let seconds = seconds % SECONDS_PER_MINUTE;
        match (self, hours, minutes, seconds) {
            (Self::English, 0, 0, s) => format!("{s}s"),
            (Self::English, 0, m, 0) => format!("{m}m"),
            (Self::English, 0, m, s) => format!("{m}m {s}s"),
            (Self::English, h, 0, 0) => format!("{h}h"),
            (Self::English, h, 0, s) => format!("{h}h {s}s"),
            (Self::English, h, m, 0) => format!("{h}h {m}m"),
            (Self::English, h, m, s) => format!("{h}h {m}m {s}s"),
            (Self::SimplifiedChinese, 0, 0, s) => format!("{s} 秒"),
            (Self::SimplifiedChinese, 0, m, 0) => format!("{m} 分钟"),
            (Self::SimplifiedChinese, 0, m, s) => format!("{m} 分 {s} 秒"),
            (Self::SimplifiedChinese, h, 0, 0) => format!("{h} 小时"),
            (Self::SimplifiedChinese, h, 0, s) => format!("{h} 小时 {s} 秒"),
            (Self::SimplifiedChinese, h, m, 0) => format!("{h} 小时 {m} 分"),
            (Self::SimplifiedChinese, h, m, s) => format!("{h} 小时 {m} 分 {s} 秒"),
        }
    }

    pub fn relative_age(self, elapsed: Duration) -> String {
        let seconds = elapsed.as_secs();
        if seconds < SECONDS_PER_MINUTE {
            self.text(Text::JustNow).to_owned()
        } else if seconds < SECONDS_PER_HOUR {
            self.format_ago(seconds / SECONDS_PER_MINUTE, "minute", "minutes", "分钟前")
        } else if seconds < SECONDS_PER_DAY {
            self.format_ago(seconds / SECONDS_PER_HOUR, "hour", "hours", "小时前")
        } else {
            self.format_ago(seconds / SECONDS_PER_DAY, "day", "days", "天前")
        }
    }

    fn format_ago(self, count: u64, singular: &str, plural: &str, chinese_suffix: &str) -> String {
        match self {
            Self::English => format!("{count} {} ago", if count == 1 { singular } else { plural }),
            Self::SimplifiedChinese => format!("{count} {chinese_suffix}"),
        }
    }

    pub fn created(self, age: &str) -> String {
        match self {
            Self::English => format!("Created {age}"),
            Self::SimplifiedChinese => format!("创建于 {age}"),
        }
    }

    pub fn received_from(self, name: &str, detail: &str) -> String {
        match self {
            Self::English => format!("From {name} · {detail}"),
            Self::SimplifiedChinese => format!("来自 {name} · {detail}"),
        }
    }

    pub fn sent_to(self, name: &str, detail: &str) -> String {
        match self {
            Self::English => format!("To {name} · {detail}"),
            Self::SimplifiedChinese => format!("发送给 {name} · {detail}"),
        }
    }

    pub fn save_to_downloads(self, name: &str) -> String {
        match self {
            Self::English => format!("Save to Downloads / {name}"),
            Self::SimplifiedChinese => format!("保存到 下载 / {name}"),
        }
    }

    pub fn receive_files(self, count: usize) -> String {
        let files = self.files(count);
        match self {
            Self::English => format!("Receive {files}"),
            Self::SimplifiedChinese => format!("接收这 {files}"),
        }
    }

    pub fn transfer_rate(self, bytes_per_second: u64, remaining_seconds: u32) -> String {
        let rate = super::format_rate(bytes_per_second);
        match self {
            Self::English => format!("{rate} · {remaining_seconds} s left"),
            Self::SimplifiedChinese => format!("{rate} · 剩余 {remaining_seconds} 秒"),
        }
    }

    pub fn format_eta(self, remaining_bytes: u64, bytes_per_second: u64) -> Option<String> {
        if remaining_bytes == 0 || bytes_per_second == 0 {
            return None;
        }
        let seconds = remaining_bytes.div_ceil(bytes_per_second);
        let duration = self.priority_time(seconds);
        Some(match self {
            Self::English => format!("{duration} left"),
            Self::SimplifiedChinese => format!("剩余 {duration}"),
        })
    }

    pub fn safe_display_name(raw: &str) -> String {
        sanitize_display_text(raw).into_owned()
    }

    pub fn safe_invalid_catalog_name(raw: &str) -> String {
        sanitize_invalid_catalog_name(raw).into_owned()
    }
}
