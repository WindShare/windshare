use super::{Language, Text};
use crate::model::ShareError;
use std::{borrow::Cow, fmt::Write as _, time::Duration};

#[cfg(test)]
#[path = "formatting_tests.rs"]
mod tests;

const MAX_OMISSION_PREVIEW_ITEMS: usize = 2;
const SECONDS_PER_MINUTE: u64 = 60;
const SECONDS_PER_HOUR: u64 = 60 * SECONDS_PER_MINUTE;
const SECONDS_PER_DAY: u64 = 24 * SECONDS_PER_HOUR;

const fn is_unsafe_display_char(ch: char) -> bool {
    // Control chars, Unicode line/paragraph separators (U+2028..=U+2029), and
    // BiDi formatting controls can break card wrapping or reorder trailing labels.
    ch.is_control()
        || matches!(
            ch,
            '\u{061C}' | '\u{200E}'..='\u{200F}' | '\u{2028}'..='\u{202E}' | '\u{2066}'..='\u{2069}'
        )
}

pub(super) fn sanitize_display_text(text: &str) -> Cow<'_, str> {
    if !text.chars().any(is_unsafe_display_char) {
        return Cow::Borrowed(text);
    }
    let mut sanitized = String::with_capacity(text.len());
    for ch in text.chars() {
        match ch {
            '\n' => sanitized.push_str(r"\n"),
            '\r' => sanitized.push_str(r"\r"),
            '\t' => sanitized.push_str(r"\t"),
            _ if is_unsafe_display_char(ch) => {
                let _ = write!(sanitized, "\\u{{{:04X}}}", u32::from(ch));
            }
            _ => sanitized.push(ch),
        }
    }
    Cow::Owned(sanitized)
}

fn item_display_name(path: &str) -> Option<Cow<'_, str>> {
    path.trim_end_matches(['/', '\\'])
        .rsplit(['/', '\\'])
        .next()
        .filter(|name| !name.is_empty())
        .map(sanitize_display_text)
}

fn path_segments(path: &str) -> Vec<&str> {
    let trimmed = path
        .strip_prefix(r"\\?\UNC\")
        .or_else(|| path.strip_prefix(r"\\?\"))
        .unwrap_or(path);
    trimmed
        .split(['/', '\\'])
        .filter(|segment| !segment.is_empty() && *segment != ".")
        .collect()
}

fn path_separator(path: &str) -> &'static str {
    if path.contains('\\') { "\\" } else { "/" }
}

fn distinguishing_display_names(first_path: &str, second_path: &str) -> Option<(String, String)> {
    let first = path_segments(first_path);
    let second = path_segments(second_path);
    if first.is_empty() || second.is_empty() {
        return None;
    }
    // Upstream osfs already proved the leaf names collide under Unicode 15
    // folding; expand from the right only when the parent paths actually differ.
    let first_parents = &first[..first.len() - 1];
    let second_parents = &second[..second.len() - 1];
    let extra_parents = if first_parents == second_parents {
        0
    } else {
        let common_suffix = first_parents
            .iter()
            .rev()
            .zip(second_parents.iter().rev())
            .take_while(|(left, right)| left == right)
            .count();
        common_suffix + 1
    };
    let format_tail = |segments: &[&str], sep: &str| {
        let keep = (extra_parents + 1).min(segments.len());
        let joined = segments[segments.len() - keep..].join(sep);
        sanitize_display_text(&joined).into_owned()
    };
    Some((
        format_tail(&first, path_separator(first_path)),
        format_tail(&second, path_separator(second_path)),
    ))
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
        let examples: Vec<String> = omissions
            .samples
            .iter()
            .take(MAX_OMISSION_PREVIEW_ITEMS)
            .map(|sample| {
                let name = sanitize_display_text(&sample.name);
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

    pub fn active_transfers(self, count: usize) -> String {
        match self {
            Self::English => format!("{count} in progress"),
            Self::SimplifiedChinese => format!("{count} 项进行中"),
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

    pub fn transfer_rate(self, mbps: f32, remaining_seconds: u32) -> String {
        match self {
            Self::English => format!("{mbps:.1} MB/s · {remaining_seconds} s left"),
            Self::SimplifiedChinese => format!("{mbps:.1} MB/s · 剩余 {remaining_seconds} 秒"),
        }
    }

    pub fn format_bytes(bytes: u64) -> String {
        const KIB: f64 = 1024.0;
        const MIB: f64 = KIB * 1024.0;
        const GIB: f64 = MIB * 1024.0;
        const TIB: f64 = GIB * 1024.0;
        #[allow(clippy::cast_precision_loss)]
        let value = bytes as f64;
        if bytes < 1024 {
            format!("{bytes} B")
        } else if value < MIB {
            format!("{:.1} KB", value / KIB)
        } else if value < GIB {
            format!("{:.1} MB", value / MIB)
        } else if value < TIB {
            format!("{:.2} GB", value / GIB)
        } else {
            format!("{:.2} TB", value / TIB)
        }
    }

    pub fn format_speed(bytes_per_second: u64) -> String {
        format!("{}/s", Self::format_bytes(bytes_per_second))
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

    pub fn save_to_folder(self, folder_name: &str) -> String {
        let name = sanitize_display_text(folder_name);
        match self {
            Self::English => format!("Save to {name}"),
            Self::SimplifiedChinese => format!("保存到 {name}"),
        }
    }

    pub fn save_folder_tooltip(self, full_path: &str) -> String {
        let trimmed = full_path.trim();
        if trimmed.is_empty() {
            return self.text(Text::ChooseSaveFolder).to_owned();
        }
        let path = sanitize_display_text(trimmed);
        format!("{} · {path}", self.text(Text::ChooseSaveFolder))
    }

    pub fn selection_summary(self, folders: usize, files: usize, excluded: usize) -> String {
        let mut parts = Vec::new();
        if folders > 0 {
            parts.push(match self {
                Self::English => format!(
                    "{folders} {}",
                    if folders == 1 { "folder" } else { "folders" }
                ),
                Self::SimplifiedChinese => format!("{folders} 个文件夹"),
            });
        }
        if files > 0 {
            parts.push(self.files(files));
        }
        if excluded > 0 {
            parts.push(match self {
                Self::English => format!("{excluded} excluded"),
                Self::SimplifiedChinese => format!("排除 {excluded} 项"),
            });
        }
        parts.join(" · ")
    }

    pub fn receive_selection_action(self, folders: usize, files: usize, excluded: usize) -> String {
        let total = folders + files;
        if excluded == 0 {
            return match self {
                Self::English => format!("Receive {total} selected"),
                Self::SimplifiedChinese => format!("接收已选 {total} 项"),
            };
        }
        let target = match (self, folders, files) {
            (Self::English, 1, 0) => "1 folder".to_owned(),
            (Self::English, n, 0) => format!("{n} folders"),
            (Self::English, 0, n) => self.files(n),
            (Self::English, _, _) => format!("{total} items"),
            (Self::SimplifiedChinese, n, 0) => format!("{n} 个文件夹"),
            (Self::SimplifiedChinese, 0, n) => self.files(n),
            (Self::SimplifiedChinese, _, _) => format!("已选 {total} 项"),
        };
        match self {
            Self::English => format!("Receive {target} ({excluded} excluded)"),
            Self::SimplifiedChinese => format!("接收 {target}（排除 {excluded} 项）"),
        }
    }

    pub fn loading_named_folder(self, folder_name: &str) -> String {
        let name = sanitize_display_text(folder_name);
        if name.is_empty() {
            return self.text(Text::LoadingFolder).to_owned();
        }
        match self {
            Self::English => format!("Loading {name}…"),
            Self::SimplifiedChinese => format!("正在加载 {name}…"),
        }
    }

    pub fn unfinished_downloads_found(self, count: usize) -> String {
        if count <= 1 {
            return self.text(Text::UnfinishedDownloadFound).to_owned();
        }
        match self {
            Self::English => format!("{count} unfinished downloads found"),
            Self::SimplifiedChinese => format!("发现 {count} 个未完成的下载"),
        }
    }

    pub fn scanning_entries(self, count: u64) -> String {
        match self {
            Self::English => format!("Scanning folder ({count} items)…"),
            Self::SimplifiedChinese => format!("正在扫描文件夹（已发现 {count} 项）…"),
        }
    }

    pub fn omitted_entries_note(self, count: u64) -> String {
        match self {
            Self::English => format!(
                "{count} {} could not be shared by the sender",
                if count == 1 { "item" } else { "items" }
            ),
            Self::SimplifiedChinese => format!("发送端跳过了 {count} 个无法分享的项目"),
        }
    }

    pub fn page_label(self, page_index: u32) -> String {
        let page = page_index + 1;
        match self {
            Self::English => format!("Page {page}"),
            Self::SimplifiedChinese => format!("第 {page} 页"),
        }
    }

    pub fn files_progress(self, published: u64, discovered: u64) -> String {
        match self {
            Self::English => format!("{published} / {discovered} files"),
            Self::SimplifiedChinese => format!("{published} / {discovered} 个文件"),
        }
    }

    pub fn discovering_files_progress(self, published: u64, discovered: u64) -> String {
        match self {
            Self::English => format!("{published} / {discovered}+ files"),
            Self::SimplifiedChinese => format!("{published} / {discovered}+ 个文件"),
        }
    }

    pub fn saved_bytes_label(self, bytes: u64) -> String {
        let formatted = Self::format_bytes(bytes);
        match self {
            Self::English => format!("{formatted} saved"),
            Self::SimplifiedChinese => format!("已保存 {formatted}"),
        }
    }

    pub fn name_adjustments_note(self, count: u64) -> String {
        match self {
            Self::English => format!(
                "{count} {} saved with compatible names",
                if count == 1 { "item" } else { "items" }
            ),
            Self::SimplifiedChinese => format!("{count} 项已自动调整为兼容名称"),
        }
    }

    pub fn receive_open_error(self, error: &windshare_host::Failure) -> String {
        match error.code.as_str() {
            "invalid_receive_link" => self.text(Text::InvalidReceiveLink).to_owned(),
            "invalid_receive_key" => self.text(Text::InvalidReceiveKey).to_owned(),
            "receive_key_mismatch" => self.text(Text::ReceiveKeyMismatch).to_owned(),
            "receive_key_conflict" => self.text(Text::ReceiveKeyConflict).to_owned(),
            _ => self.failure_message(error),
        }
    }

    pub fn safe_display_name(raw: &str) -> String {
        sanitize_display_text(raw).into_owned()
    }

    pub fn pending_resume_hint(self, count: usize) -> String {
        match self {
            Self::English => {
                if count <= 1 {
                    "1 unfinished download waiting · paste its link to resume".into()
                } else {
                    format!("{count} unfinished downloads waiting · paste a link to resume")
                }
            }
            Self::SimplifiedChinese => format!("有 {count} 个未完成的下载，粘贴原链接即可继续"),
        }
    }

    pub fn more_transfers_badge(self, extra: usize) -> String {
        match self {
            Self::English => format!("+{extra} more"),
            Self::SimplifiedChinese => format!("另有 {extra} 项"),
        }
    }
}
