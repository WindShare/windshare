use super::{Language, Text};
use std::fmt::Write as _;
use windshare_host::{Failure, ReceiveCleanupScope, ReceiveTransfer};

#[cfg(test)]
#[path = "engine_failure_tests.rs"]
mod tests;

const MIN_HUMAN_RETRY_AFTER_MS: i64 = 1_000;

impl Language {
    pub fn engine_failure_message(self, failure: &Failure) -> Option<String> {
        let cleanup_context = matches!(
            failure.code.as_str(),
            "receive_cleanup_failed" | "discard_failed"
        );
        let base = self
            .host_failure_text(&failure.code)
            .or_else(|| {
                cleanup_context
                    .then(|| self.cleanup_engine_code_text(failure))
                    .flatten()
            })
            .or_else(|| self.engine_code_text(failure))?;
        Some(self.append_retry_after(base.to_owned(), failure.retry_after_ms))
    }

    /// Formats a teardown/cleanup failure using explicit scope-specific wording so
    /// output cleanup errors never reuse network/write copy and runtime teardown
    /// errors never misreport temporary-file cleanup problems.
    pub fn cleanup_failure_message(self, failure: &Failure, scope: ReceiveCleanupScope) -> String {
        if let Some(config) = failure.config_failure.as_deref() {
            return self.config_failure_error(config);
        }
        match scope {
            ReceiveCleanupScope::Runtime => self.runtime_teardown_text().to_owned(),
            ReceiveCleanupScope::Output => {
                let base = self
                    .host_failure_text(&failure.code)
                    .or_else(|| self.cleanup_engine_code_text(failure))
                    .or_else(|| self.engine_code_text(failure));
                if let Some(text) = base {
                    return self.append_retry_after(text.to_owned(), failure.retry_after_ms);
                }
                if !failure.message.trim().is_empty() {
                    return failure.message.clone();
                }
                self.cleanup_unexpected_text().to_owned()
            }
        }
    }

    pub fn secondary_cleanup_failure_message(
        self,
        failure: &Failure,
        scope: ReceiveCleanupScope,
    ) -> String {
        let detail = self.cleanup_failure_message(failure, scope);
        match scope {
            ReceiveCleanupScope::Runtime => detail,
            ReceiveCleanupScope::Output => match self {
                Self::English => format!("Cleanup also failed: {detail}"),
                Self::SimplifiedChinese => format!("清理也失败了：{detail}"),
            },
        }
    }

    fn append_retry_after(self, mut text: String, retry_after_ms: Option<i64>) -> String {
        if let Some(retry_ms) = retry_after_ms
            && retry_ms >= MIN_HUMAN_RETRY_AFTER_MS
        {
            let seconds = u64::try_from(retry_ms).unwrap_or(0).div_ceil(1_000);
            let duration = self.priority_time(seconds);
            match self {
                Self::English => {
                    let _ = write!(text, " Retry in {duration}.");
                }
                Self::SimplifiedChinese => {
                    let _ = write!(text, " 请 {duration} 后重试。");
                }
            }
        }
        text
    }

    const fn cleanup_unexpected_text(self) -> &'static str {
        match self {
            Self::English => "An unexpected error occurred while cleaning up temporary files.",
            Self::SimplifiedChinese => "清理临时文件时发生意外错误。",
        }
    }

    const fn runtime_teardown_text(self) -> &'static str {
        match self {
            Self::English => "Could not finish closing transfer resources cleanly.",
            Self::SimplifiedChinese => "未能正常释放传输收尾资源。",
        }
    }

    fn cleanup_engine_code_text(self, failure: &Failure) -> Option<&'static str> {
        let code = failure.engine_code.as_deref()?;
        if code == "destination_binding_failed" {
            return Some(self.destination_binding_text(failure.destination_binding.as_deref()));
        }
        match (self, code) {
            (Self::English, "deadline") => Some("Cleaning up temporary files timed out."),
            (Self::SimplifiedChinese, "deadline") => Some("清理临时文件超时。"),
            (Self::English, "canceled") => Some("Cleaning up temporary files was interrupted."),
            (Self::SimplifiedChinese, "canceled") => Some("清理临时文件时被中断。"),
            (Self::English, "output_busy") => Some(
                "Some temporary files are still in use. Close apps using them and retry cleanup.",
            ),
            (Self::SimplifiedChinese, "output_busy") => {
                Some("部分临时文件正被占用，请关闭相关程序后重试清理。")
            }
            (Self::English, "output_needs_attention") => {
                Some("Temporary download data could not be cleaned up safely.")
            }
            (Self::SimplifiedChinese, "output_needs_attention") => {
                Some("暂时无法安全清理未完成的下载数据。")
            }
            (Self::English, "owned_object_unknown") => Some(
                "Files in the save folder changed unexpectedly, so temporary data could not be removed safely.",
            ),
            (Self::SimplifiedChinese, "owned_object_unknown") => {
                Some("目标目录文件归属发生变化，无法安全清理临时数据。")
            }
            (Self::English, "output_no_space") => {
                Some("Not enough disk space in the save folder while finishing cleanup.")
            }
            (Self::SimplifiedChinese, "output_no_space") => {
                Some("清理临时文件时保存目录所在磁盘空间不足。")
            }
            (Self::English, "output_failed") => Some(
                "Could not clean up temporary files in the save folder. Check folder permissions.",
            ),
            (Self::SimplifiedChinese, "output_failed") => {
                Some("无法清理保存目录中的临时文件，请检查目录权限。")
            }
            (_, "unexpected") => Some(self.cleanup_unexpected_text()),
            _ => None,
        }
    }

    pub fn item_failure_kind_label(self, kind: &str) -> &'static str {
        match (self, kind) {
            (Self::English, "collision") => "name conflict at destination",
            (Self::SimplifiedChinese, "collision") => "目标位置已有同名文件",
            (Self::English, "source_changed") => "changed on sender",
            (Self::SimplifiedChinese, "source_changed") => "发送端已变更",
            (Self::English, "source_unavailable" | "unavailable") => "unavailable on sender",
            (Self::SimplifiedChinese, "source_unavailable" | "unavailable") => "发送端暂不可读",
            (Self::English, "share_stopped") => "share ended",
            (Self::SimplifiedChinese, "share_stopped") => "分享已结束",
            (Self::English, "timed_out") => "timed out",
            (Self::SimplifiedChinese, "timed_out") => "超时",
            (Self::English, "interrupted") => "interrupted",
            (Self::SimplifiedChinese, "interrupted") => "已中断",
            (Self::English, "output") => "could not write locally",
            (Self::SimplifiedChinese, "output") => "本地写入失败",
            (Self::English, "revision-conflict") => "file version changed",
            (Self::SimplifiedChinese, "revision-conflict") => "文件版本冲突",
            (Self::English, "publication-unknown") => "save state needs check",
            (Self::SimplifiedChinese, "publication-unknown") => "保存状态待确认",
            (Self::English, "checkpoint-invalid") => "saved progress invalid",
            (Self::SimplifiedChinese, "checkpoint-invalid") => "临时文件与断点不符",
            (Self::English, "owned-object-unknown") => "file ownership unknown",
            (Self::SimplifiedChinese, "owned-object-unknown") => "无法确认文件归属",
            (Self::English, "item_blocked") => "blocked by local state",
            (Self::SimplifiedChinese, "item_blocked") => "本地状态受阻",
            (Self::English, _) => "transfer failed",
            (Self::SimplifiedChinese, _) => "传输失败",
        }
    }

    pub fn retained_attention_detail(self, attention: &str) -> &'static str {
        match (self, attention) {
            (Self::English, ReceiveTransfer::ATTENTION_UNCLAIMED_STAGE) => {
                "Check the temporary folder. Move any unverified files, including .part files, elsewhere before retrying cleanup."
            }
            (Self::SimplifiedChinese, ReceiveTransfer::ATTENTION_UNCLAIMED_STAGE) => {
                "请检查临时文件夹，移出无法确认归属的 .part 等文件后重试清理。"
            }
            (Self::English, ReceiveTransfer::ATTENTION_CLEANUP_PENDING) => {
                "Cleanup is incomplete. If files are in use, close them and try again."
            }
            (Self::SimplifiedChinese, ReceiveTransfer::ATTENTION_CLEANUP_PENDING) => {
                "上次清理未完成。若文件正被占用，请关闭相关程序后重试。"
            }
            (Self::English, ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN) => {
                "The target folder or file changed outside WindShare."
            }
            (Self::SimplifiedChinese, ReceiveTransfer::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN) => {
                "目标文件夹或文件在 WindShare 外部发生了变化。"
            }
            (Self::English, ReceiveTransfer::ATTENTION_LEASE_OWNERSHIP_UNKNOWN) => {
                "The download lock could not be verified safely."
            }
            (Self::SimplifiedChinese, ReceiveTransfer::ATTENTION_LEASE_OWNERSHIP_UNKNOWN) => {
                "无法安全验证下载锁状态。"
            }
            (Self::English, _) => {
                "Saved partial data could not be resumed safely. Clear it to start fresh."
            }
            (Self::SimplifiedChinese, _) => "保留的断点数据状态异常，请清除后重新下载。",
        }
    }

    fn host_failure_text(self, code: &str) -> Option<&'static str> {
        match (self, code) {
            (Self::English, "receive_session_required") => {
                Some("Open the share link first to resume this download.")
            }
            (Self::SimplifiedChinese, "receive_session_required") => {
                Some("请先重新打开分享链接，再继续此下载。")
            }
            (Self::English, Failure::CODE_OUTPUT_OPERATION_ALREADY_RUNNING) => {
                Some("Another program was handling the same download at the time.")
            }
            (Self::SimplifiedChinese, Failure::CODE_OUTPUT_OPERATION_ALREADY_RUNNING) => {
                Some("当时有其他程序正在处理同一项下载。")
            }
            (Self::English, "receive_requires_attention") => Some(
                "This unfinished download cannot be resumed. Choose Download again or discard its partial data.",
            ),
            (Self::SimplifiedChinese, "receive_requires_attention") => {
                Some("该未完成下载无法继续续传，请点击「重新下载」或先清除未完成数据。")
            }
            (Self::English, "receive_needs_new_link") => Some(
                "The changed items cannot be finished from this link. Ask the sender to share again.",
            ),
            (Self::SimplifiedChinese, "receive_needs_new_link") => {
                Some("已变更的项目无法通过此链接完成，请让发送方重新分享。")
            }
            (Self::English, "share_stopped") => {
                Some("The sender stopped sharing. Ask for a new link.")
            }
            (Self::SimplifiedChinese, "share_stopped") => {
                Some("分享者已停止分享，请向对方索取新链接。")
            }
            (Self::English, "discard_cleanup_pending") => {
                Some("Some temporary files remain. If they are in use, close them and try again.")
            }
            (Self::SimplifiedChinese, "discard_cleanup_pending") => {
                Some("部分临时文件未能删除。若文件正被占用，请关闭相关程序后重试。")
            }
            (Self::English, "discard_needs_attention") => {
                Some("Temporary download data could not be removed safely.")
            }
            (Self::SimplifiedChinese, "discard_needs_attention") => {
                Some("暂时无法安全清除未完成的下载数据。")
            }
            (Self::English, "retained_scan_failed") => {
                Some("Could not check for unfinished downloads.")
            }
            (Self::SimplifiedChinese, "retained_scan_failed") => Some("无法检查未完成的下载。"),
            (Self::English, Failure::CODE_QUEUE_FULL) => {
                Some("WindShare is busy. Try again shortly.")
            }
            (Self::SimplifiedChinese, Failure::CODE_QUEUE_FULL) => {
                Some("WindShare 正忙，请稍后重试。")
            }
            (Self::English, Failure::CODE_HOST_UNAVAILABLE) => {
                Some("The WindShare engine is unavailable.")
            }
            (Self::SimplifiedChinese, Failure::CODE_HOST_UNAVAILABLE) => {
                Some("WindShare 引擎不可用。")
            }
            (Self::English, "invalid_destination") => Some("Choose a valid download folder."),
            (Self::SimplifiedChinese, "invalid_destination") => Some("请选择有效的保存目录。"),
            (Self::English, "invalid_selection") => Some("The requested items are invalid."),
            (Self::SimplifiedChinese, "invalid_selection") => Some("提交的下载项目无效。"),
            (Self::English, "invalid_connectivity") => Some("Invalid connection preference."),
            (Self::SimplifiedChinese, "invalid_connectivity") => Some("无效的连接策略设置。"),
            (Self::English, Failure::CODE_RECEIVE_SELECTION_TOO_LARGE) => {
                Some("Select fewer items or download their parent folder.")
            }
            (Self::SimplifiedChinese, Failure::CODE_RECEIVE_SELECTION_TOO_LARGE) => {
                Some("所选项目过多，请减少选择或下载父文件夹。")
            }
            (Self::English, Failure::CODE_REQUEST_TOO_LARGE) => Some("The request is too large."),
            (Self::SimplifiedChinese, Failure::CODE_REQUEST_TOO_LARGE) => Some("请求内容过大。"),
            _ => None,
        }
    }

    fn engine_code_text(self, failure: &Failure) -> Option<&'static str> {
        let code = failure.engine_code.as_deref()?;
        if code == "relay_alias_unresolved"
            || (failure.code == "receive_session_failed"
                && matches!(code, "relay_unavailable" | "relay_not_found"))
        {
            let timed = failure
                .retry_after_ms
                .is_some_and(|ms| ms >= MIN_HUMAN_RETRY_AFTER_MS);
            return Some(match (self, timed) {
                (Self::English, true) => "Could not connect to the share.",
                (Self::English, false) => "Could not connect to the share. Try again later.",
                (Self::SimplifiedChinese, true) => "暂时无法连接到分享。",
                (Self::SimplifiedChinese, false) => "暂时无法连接到分享，请稍后重试。",
            });
        }
        if code == "destination_binding_failed" {
            return Some(self.destination_binding_text(failure.destination_binding.as_deref()));
        }
        match (self, code) {
            (Self::English, "share_stopped") => {
                Some("The sender stopped sharing. Ask for a new link.")
            }
            (Self::SimplifiedChinese, "share_stopped") => {
                Some("分享者已停止分享，请向对方索取新链接。")
            }
            (Self::English, "relay_not_found") => {
                Some("This share is unavailable or has already ended.")
            }
            (Self::SimplifiedChinese, "relay_not_found") => Some("该分享当前不可用或已结束。"),
            (Self::English, "share_not_ready") => Some("The share is still starting up."),
            (Self::SimplifiedChinese, "share_not_ready") => Some("分享正在准备中，请稍候重试。"),
            (Self::English, "relay_unavailable") => {
                Some("Could not reach the relay server. Check your network and try again.")
            }
            (Self::SimplifiedChinese, "relay_unavailable") => {
                Some("无法连接到中转服务器，请检查网络后重试。")
            }
            (_, "proxy_auth") => Some(self.text(Text::ProxyAuth)),
            (_, "proxy_certificate") => Some(self.text(Text::ProxyCertificate)),
            (_, "proxy_config") => Some(self.text(Text::ProxyConfig)),
            (_, "proxy_unavailable") => Some(self.text(Text::ProxyUnavailable)),
            (Self::English, "network_unavailable") => {
                Some("Network is unavailable. Check your internet connection.")
            }
            (Self::SimplifiedChinese, "network_unavailable") => {
                Some("网络不可用，请检查网络连接后重试。")
            }
            (Self::English, "capability_invalid") => {
                Some("The share link or decryption key is invalid.")
            }
            (Self::SimplifiedChinese, "capability_invalid") => Some("分享链接或解密密钥无效。"),
            (Self::English, "direct_unavailable") => {
                Some("Direct P2P connection failed. Switch connection mode to Auto to allow relay.")
            }
            (Self::SimplifiedChinese, "direct_unavailable") => {
                Some("无法建立 P2P 直连，可在设置中切换为「自动」以允许中转。")
            }
            (Self::English, "direct_policy") => {
                Some("Direct connection was rejected by the current connection mode.")
            }
            (Self::SimplifiedChinese, "direct_policy") => Some("当前连接策略不允许该直连路径。"),
            (Self::English, "direct_busy") => {
                Some("A previous direct connection attempt is still finishing.")
            }
            (Self::SimplifiedChinese, "direct_busy") => {
                Some("上一次直连尝试尚未结束，请稍后重试。")
            }
            (Self::English, "relay_access_denied") => Some("Relay access was denied."),
            (Self::SimplifiedChinese, "relay_access_denied") => Some("中转服务器拒绝了访问。"),
            (Self::English, "relay_rejected") => Some("The relay server rejected this request."),
            (Self::SimplifiedChinese, "relay_rejected") => Some("中转服务器拒绝了该请求。"),
            (Self::English, "relay_stopped") => Some("The relay reported this share has stopped."),
            (Self::SimplifiedChinese, "relay_stopped") => Some("中转服务器显示该分享已停止。"),
            (Self::English, "deadline") => {
                Some("Connection timed out. Check your network and try again.")
            }
            (Self::SimplifiedChinese, "deadline") => Some("连接超时，请检查网络后重试。"),
            (Self::English, "canceled") => Some("The transfer was cancelled."),
            (Self::SimplifiedChinese, "canceled") => Some("传输已取消。"),
            (Self::English, "selection_missing") => {
                Some("Some selected files were no longer found in this share.")
            }
            (Self::SimplifiedChinese, "selection_missing") => {
                Some("部分已选文件在分享中已不存在。")
            }
            (Self::English, "source_changed") => Some("Some items changed on the sender."),
            (Self::SimplifiedChinese, "source_changed") => Some("发送端部分项目已变更。"),
            (Self::English, "source_omitted") => {
                Some("Some items were skipped by the sender and could not be downloaded.")
            }
            (Self::SimplifiedChinese, "source_omitted") => Some("发送端跳过了部分无法分享的项目。"),
            (Self::English, "source_unavailable" | "source_missing") => {
                Some("Some files are currently unavailable on the sender.")
            }
            (Self::SimplifiedChinese, "source_unavailable" | "source_missing") => {
                Some("发送端部分文件当前不可读取。")
            }
            (Self::English, "catalog_unavailable") => {
                Some("Could not read the shared folder listing.")
            }
            (Self::SimplifiedChinese, "catalog_unavailable") => Some("无法读取分享的文件列表。"),
            (Self::English, "session_failed") => {
                Some("Connection to the sender was lost. Retry to continue.")
            }
            (Self::SimplifiedChinese, "session_failed") => {
                Some("与发送端的连接已断开，可重试继续。")
            }
            (Self::English, "output_busy") => {
                Some("The download folder is busy. Close apps using it and retry.")
            }
            (Self::SimplifiedChinese, "output_busy") => {
                Some("保存目录正被占用，请关闭相关程序后重试。")
            }
            (Self::English, "output_operation_already_running") => {
                Some("This download is already running in this folder.")
            }
            (Self::SimplifiedChinese, "output_operation_already_running") => {
                Some("该下载任务已在此目录中运行。")
            }
            (Self::English, "output_needs_attention") => {
                Some("Existing unfinished data in the save folder needs cleanup before continuing.")
            }
            (Self::SimplifiedChinese, "output_needs_attention") => {
                Some("保存目录中存在需要处理的未完成记录，请先清理后再试。")
            }
            (Self::English, "retained_output_missing") => {
                Some("Saved partial progress was not found. Start a fresh download.")
            }
            (Self::SimplifiedChinese, "retained_output_missing") => {
                Some("找不到已保存的断点进度，请重新下载。")
            }
            (Self::English, "destination_collision") => {
                Some("An existing file with the same name prevented saving.")
            }
            (Self::SimplifiedChinese, "destination_collision") => {
                Some("目标位置已有同名文件，为避免覆盖已停止写入。")
            }
            (Self::English, "checkpoint_revision_conflict") => {
                Some("The sender's file changed. Review the affected file before retrying.")
            }
            (Self::SimplifiedChinese, "checkpoint_revision_conflict") => {
                Some("发送端文件版本已更新，请检查受影响的文件。")
            }
            (Self::English, "checkpoint_failed") => {
                Some("Progress could not be saved. Check disk space and permissions, then retry.")
            }
            (Self::SimplifiedChinese, "checkpoint_failed") => {
                Some("无法保存进度，请检查磁盘空间和权限后重试。")
            }
            (Self::English, "checkpoint_invalid") => Some(
                "Restore the original temporary file or move the conflicting file aside, then retry.",
            ),
            (Self::SimplifiedChinese, "checkpoint_invalid") => {
                Some("临时文件与断点不符，请还原原文件或移走冲突文件后重试。")
            }
            (Self::English, "owned_object_unknown") => Some(
                "File ownership could not be verified. Restore the original or move the conflicting file aside, then retry.",
            ),
            (Self::SimplifiedChinese, "owned_object_unknown") => {
                Some("无法确认文件归属，请还原原文件或移走冲突文件后重试。")
            }
            (Self::English, "output_no_space") => {
                Some("Not enough disk space in the save folder. Free space and retry.")
            }
            (Self::SimplifiedChinese, "output_no_space") => {
                Some("保存目录所在磁盘空间不足，请清理空间后重试。")
            }
            (Self::English, "output_failed") => {
                Some("Could not write to the save folder. Check disk space and permissions.")
            }
            (Self::SimplifiedChinese, "output_failed") => {
                Some("无法写入保存目录，请检查磁盘空间和目录权限。")
            }
            (Self::English, "invalid_input") => Some("The transfer request is invalid."),
            (Self::SimplifiedChinese, "invalid_input") => Some("传输请求参数无效。"),
            (Self::English, "unexpected") => Some("An unexpected error occurred. Try again."),
            (Self::SimplifiedChinese, "unexpected") => Some("发生意外错误，请重试。"),
            _ => None,
        }
    }

    fn destination_binding_text(self, reason: Option<&str>) -> &'static str {
        match (self, reason) {
            (Self::English, Some("no_space")) => {
                "Not enough disk space in the save folder. Free space or choose another folder."
            }
            (Self::SimplifiedChinese, Some("no_space")) => {
                "保存目录所在磁盘空间不足，请清理空间或更换目录。"
            }
            (Self::English, Some("access_denied")) => {
                "Permission denied for the save folder. Choose a writable folder."
            }
            (Self::SimplifiedChinese, Some("access_denied")) => {
                "没有权限写入保存目录，请更换有写入权限的文件夹。"
            }
            (Self::English, Some("read_only")) => {
                "The save folder is on a read-only drive. Choose another folder."
            }
            (Self::SimplifiedChinese, Some("read_only")) => {
                "保存目录位于只读磁盘，请更换其他目录。"
            }
            (Self::English, Some("not_found")) => {
                "The save folder could not be found or created. Choose another folder."
            }
            (Self::SimplifiedChinese, Some("not_found")) => {
                "找不到或无法创建保存目录，请重新选择目录。"
            }
            (Self::English, Some("not_a_directory")) => {
                "The selected save path is not a folder. Choose a valid folder."
            }
            (Self::SimplifiedChinese, Some("not_a_directory")) => {
                "所选保存路径不是文件夹，请重新选择目录。"
            }
            (Self::English, Some("unsupported_filesystem")) => {
                "This filesystem does not support safe downloads (common on network drives). Choose a local folder."
            }
            (Self::SimplifiedChinese, Some("unsupported_filesystem")) => {
                "当前文件系统不支持安全下载（常见于网络共享盘），请选择本地磁盘目录。"
            }
            (Self::English, Some("in_use")) => {
                "The save folder is currently in use by another app. Close it and try again."
            }
            (Self::SimplifiedChinese, Some("in_use")) => "保存目录正被其他程序占用，请关闭后重试。",
            (Self::English, Some("io")) => {
                "Disk I/O error on the save folder. Check the drive or choose another folder."
            }
            (Self::SimplifiedChinese, Some("io")) => {
                "保存目录发生磁盘读写错误，请检查磁盘或更换目录。"
            }
            (Self::English, Some("changed")) => {
                "The save folder changed before saving could start. Check the folder and try again."
            }
            (Self::SimplifiedChinese, Some("changed")) => {
                "保存目录在准备写入前发生了变化，请检查目录后重试。"
            }
            (Self::English, Some("invalid_path")) => {
                "The selected save path is not a valid folder name. Choose another folder."
            }
            (Self::SimplifiedChinese, Some("invalid_path")) => {
                "所选保存路径名称无效，请重新选择目录。"
            }
            (Self::English, _) => "Could not use the selected save folder. Choose another folder.",
            (Self::SimplifiedChinese, _) => "无法使用当前保存目录，请更换其他文件夹。",
        }
    }
}
