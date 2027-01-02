use super::{
    Language, Text, format_bytes, format_bytes_floor, format_rate,
    formatting::sanitize_display_text,
};
use crate::feedback::DownloadSummary;
use std::fmt::Write as _;
use windshare_host::{BrowseLoading, ReceivePageError};

/// Minimum discovered entries before displaying incremental scan progress;
/// smaller values reflect the sender's initial first-entry heartbeat rather than a large scan.
pub const SCAN_PROGRESS_DISPLAY_THRESHOLD: u64 = 100;

impl Language {
    pub fn save_to_folder(self, folder_name: &str) -> String {
        let name = sanitize_display_text(folder_name);
        match self {
            Self::English => format!("Save to {name}"),
            Self::SimplifiedChinese => format!("保存到 {name}"),
        }
    }

    pub fn save_folder_tooltip(self, full_path: &str) -> String {
        if full_path.trim().is_empty() {
            return self.text(Text::ChooseSaveFolder).to_owned();
        }
        let path = sanitize_display_text(full_path);
        format!("{} · {path}", self.text(Text::ChooseSaveFolder))
    }

    pub fn selection_summary(
        self,
        folders: usize,
        files: usize,
        excluded: usize,
        selected_file_bytes: Option<u64>,
    ) -> String {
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
        if let Some(bytes) = selected_file_bytes {
            parts.push(format_bytes(bytes));
        }
        parts.join(" · ")
    }

    pub fn directory_item_count(self, count: usize, paginated: bool) -> String {
        if paginated {
            return match self {
                Self::English => format!("{count} on page"),
                Self::SimplifiedChinese => format!("本页 {count} 项"),
            };
        }
        match self {
            Self::English => format!("{count} {}", if count == 1 { "item" } else { "items" }),
            Self::SimplifiedChinese => format!("{count} 项"),
        }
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

    pub fn browse_loading_label(self, loading: &BrowseLoading) -> String {
        let name = sanitize_display_text(&loading.directory_name);
        let blank = name.trim().is_empty();
        if let Some(count) = loading
            .discovered_entries
            .filter(|&n| n >= SCAN_PROGRESS_DISPLAY_THRESHOLD)
        {
            return match (self, blank) {
                (Self::English, true) => format!("Scanning folder · {count} items…"),
                (Self::English, false) => format!("Scanning {name} · {count} items…"),
                (Self::SimplifiedChinese, true) => format!("正在扫描文件夹 · 已发现 {count} 项…"),
                (Self::SimplifiedChinese, false) => format!("正在扫描 {name} · 已发现 {count} 项…"),
            };
        }
        if blank {
            return self.text(Text::LoadingFolder).to_owned();
        }
        match self {
            Self::English => format!("Opening {name}…"),
            Self::SimplifiedChinese => format!("正在打开 {name}…"),
        }
    }

    pub fn download_summary(self, summary: DownloadSummary) -> String {
        let (title, separator) = match self {
            Self::English => ("Downloads", ", "),
            Self::SimplifiedChinese => ("下载", "，"),
        };
        let mut text = title.to_owned();
        let mut prefix = " · ";
        for (count, english, chinese) in [
            (summary.completed, "completed", "项完成"),
            (summary.partial, "partial", "项部分完成"),
            (summary.failed, "failed", "项失败"),
        ] {
            if count == 0 {
                continue;
            }
            let label = match self {
                Self::English => english,
                Self::SimplifiedChinese => chinese,
            };
            let _ = write!(text, "{prefix}{count} {label}");
            prefix = separator;
        }
        text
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

    pub fn omitted_entries_note(self, count: u64) -> String {
        match self {
            Self::English => format!(
                "{count} {} could not be shared by the sender",
                if count == 1 { "item" } else { "items" }
            ),
            Self::SimplifiedChinese => format!("发送端跳过了 {count} 个无法分享的项目"),
        }
    }

    pub fn page_label(self, page_index: u32, page_count: u32) -> String {
        let page = page_index.saturating_add(1);
        if page_count > 1 {
            match self {
                Self::English => format!("Page {page} / {page_count}"),
                Self::SimplifiedChinese => format!("第 {page} / {page_count} 页"),
            }
        } else {
            match self {
                Self::English => format!("Page {page}"),
                Self::SimplifiedChinese => format!("第 {page} 页"),
            }
        }
    }

    pub fn files_progress(self, published: u64, discovered: u64) -> String {
        match self {
            Self::English => format!("{published} / {discovered} files"),
            Self::SimplifiedChinese => format!("{published} / {discovered} 个文件"),
        }
    }

    pub fn saved_bytes_label(self, bytes: u64) -> String {
        let formatted = format_bytes_floor(bytes);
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
            "pickup_refused" => self.text(Text::PickupRefused).to_owned(),
            "pickup_uncertain" => self.text(Text::PickupInterrupted).to_owned(),
            "pickup_unsupported" => self.text(Text::PickupUnsupported).to_owned(),
            "pickup_busy" => self.text(Text::PickupTryLater).to_owned(),
            "pickup_unavailable" => self.text(Text::PickupConnectionFailed).to_owned(),
            "invalid_receive_link" | "invalid_pickup_code" => {
                self.text(Text::InvalidReceiveLink).to_owned()
            }
            "invalid_receive_key" => self.text(Text::InvalidReceiveKey).to_owned(),
            "receive_key_mismatch" => self.text(Text::ReceiveKeyMismatch).to_owned(),
            "receive_key_conflict" => self.text(Text::ReceiveKeyConflict).to_owned(),
            _ => self.failure_message(error),
        }
    }

    pub fn browse_page_error_detail(self, error: &ReceivePageError, root_scope: bool) -> String {
        if error.is_source_changed() {
            return match (self, root_scope) {
                (Self::English, true) => {
                    "This folder changed on the sender and cannot be loaded from this link. Ask the sender to share again."
                        .to_owned()
                }
                (Self::English, false) => {
                    "This folder changed on the sender and cannot be loaded from this link."
                        .to_owned()
                }
                (Self::SimplifiedChinese, true) => {
                    "发送端该文件夹已变更，无法通过此链接读取，请让发送方重新分享。".to_owned()
                }
                (Self::SimplifiedChinese, false) => {
                    "发送端该文件夹已变更，无法通过此链接读取。".to_owned()
                }
            };
        }
        self.failure_message(&error.failure)
    }

    pub fn browse_page_error_banner(self, error: &ReceivePageError) -> String {
        if error.is_source_changed() {
            return self.browse_page_error_detail(error, false);
        }
        let detail = self.failure_message(&error.failure);
        if detail.is_empty() {
            return self.text(Text::DirectoryLoadFailed).to_owned();
        }
        match self {
            Self::English => format!("{} {detail}", self.text(Text::DirectoryLoadFailed)),
            Self::SimplifiedChinese => format!("{}{detail}", self.text(Text::DirectoryLoadFailed)),
        }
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

    pub fn transfer_filter_label(label: &str, count: usize) -> String {
        if count > 0 {
            format!("{label} {count}")
        } else {
            label.to_owned()
        }
    }

    pub fn transfer_section_heading(title: &str, count: usize) -> String {
        format!("{title} · {count}")
    }

    pub fn receiving_statusbar(self, count: usize, bytes_per_second: u64) -> String {
        if bytes_per_second > 0 {
            let rate = format_rate(bytes_per_second);
            return match (self, count) {
                (Self::English, 1) => format!("Receiving · {rate}"),
                (Self::English, n) => format!("Receiving · {n} items · {rate}"),
                (Self::SimplifiedChinese, 1) => format!("接收中 · {rate}"),
                (Self::SimplifiedChinese, n) => format!("接收中 · {n} 项 · {rate}"),
            };
        }
        match (self, count) {
            (Self::English, 1) => "Receiving · 1 item".into(),
            (Self::English, n) => format!("Receiving · {n} items"),
            (Self::SimplifiedChinese, n) => format!("接收中 · {n} 项"),
        }
    }

    pub fn resume_guide_banner(self, name: &str, saved_bytes: u64) -> String {
        let safe = sanitize_display_text(name);
        if saved_bytes > 0 {
            let saved = format_bytes_floor(saved_bytes);
            match self {
                Self::English => format!("Paste the link for “{safe}” ({saved} saved)"),
                Self::SimplifiedChinese => format!("粘贴链接以继续「{safe}」（已保存 {saved}）"),
            }
        } else {
            match self {
                Self::English => format!("Paste the link for “{safe}” to resume"),
                Self::SimplifiedChinese => format!("粘贴链接以继续「{safe}」"),
            }
        }
    }

    pub fn resume_mismatch_notice(self, name: &str) -> String {
        let safe = sanitize_display_text(name);
        match self {
            Self::English => {
                format!("This link doesn’t match “{safe}”. You can still browse normally.")
            }
            Self::SimplifiedChinese => {
                format!("此链接与待续传的「{safe}」不匹配，仍可正常浏览当前分享。")
            }
        }
    }
}
