use super::{Language, startup};
use crate::{
    feedback::{CommandNotice, ErrorMessage},
    live::SubmissionError,
};
use windshare_activation::macos::SelectionUrlError;
use windshare_host::{AdmissionError, RepeatError, SelectionError};

#[cfg(test)]
#[path = "activation_tests.rs"]
mod tests;

pub fn activation_failure(error: &(dyn std::error::Error + 'static)) -> String {
    if let Some(reason) = error.downcast_ref::<SelectionUrlError>() {
        return Language::load().selection_url_error(*reason).to_owned();
    }
    startup::localize_failure(error).unwrap_or_else(|| error.to_string())
}

impl Language {
    #[cfg(target_os = "macos")]
    pub fn dock_handoff_notice(self, accepted: usize, failed: usize, reason: &str) -> String {
        let total = accepted + failed;
        if total <= 1 {
            return reason.to_owned();
        }
        match self {
            Self::English => {
                format!("WindShare confirmed {accepted} of {total} Dock requests. {reason}")
            }
            Self::SimplifiedChinese => {
                format!("共 {total} 次程序坞请求，已确认接收 {accepted} 次。{reason}")
            }
        }
    }

    #[cfg(target_os = "macos")]
    pub fn dock_selection_failure(self, request: usize, reason: &str) -> String {
        match self {
            Self::English => format!("Request {request} couldn’t start a share. {reason}"),
            Self::SimplifiedChinese => format!("第 {request} 次请求未能创建分享。{reason}"),
        }
    }

    #[cfg(target_os = "macos")]
    pub const fn dock_startup_failure(
        self,
        failure: &windshare_activation::launch::StartupFailure,
    ) -> &'static str {
        use windshare_activation::launch::StartupFailure;
        match (self, failure) {
            (Self::English, StartupFailure::Listener(_)) => {
                "WindShare couldn’t set up local communication. Reopen the app and try again."
            }
            (Self::SimplifiedChinese, StartupFailure::Listener(_)) => {
                "WindShare 无法建立本地通信。请重新打开应用后重试。"
            }
            (Self::English, StartupFailure::Controller(_)) => {
                "WindShare couldn’t start its background service. Reopen the app and try again."
            }
            (Self::SimplifiedChinese, StartupFailure::Controller(_)) => {
                "WindShare 无法启动后台服务。请重新打开应用后重试。"
            }
            (Self::English, StartupFailure::Application(_)) => {
                "WindShare couldn’t start. Open it in Finder and try again."
            }
            (Self::SimplifiedChinese, StartupFailure::Application(_)) => {
                "WindShare 启动失败。请从访达打开应用后重试。"
            }
        }
    }

    #[cfg(target_os = "macos")]
    pub const fn dock_handoff_not_submitted(self) -> &'static str {
        match self {
            Self::English => "Couldn’t send the Dock request. Reopen WindShare and try again.",
            Self::SimplifiedChinese => "未能发送程序坞请求。请重新打开 WindShare 后重试。",
        }
    }

    #[cfg(target_os = "macos")]
    pub const fn dock_handoff_unconfirmed(self) -> &'static str {
        match self {
            Self::English => {
                "Couldn’t confirm every Dock request. Check WindShare before trying again."
            }
            Self::SimplifiedChinese => "部分来自程序坞的操作未能确认。重试前，请先查看 WindShare。",
        }
    }

    pub const fn selection_url_error(self, error: SelectionUrlError) -> &'static str {
        match (self, error) {
            (Self::English, SelectionUrlError::Empty) => {
                "No local files or folders were received. Please select local files or folders and try again."
            }
            (Self::SimplifiedChinese, SelectionUrlError::Empty) => {
                "未收到本地文件或文件夹。请选择本地文件或文件夹后重试。"
            }
            (_, SelectionUrlError::TooManyItems) => self.share_selection_too_large_text(),
            (Self::English, SelectionUrlError::NonLocal) => {
                "One or more selected items are not local files or folders. Please select local files or folders and try again."
            }
            (Self::SimplifiedChinese, SelectionUrlError::NonLocal) => {
                "所选项目中包含非本地文件或文件夹。请选择本地文件或文件夹后重试。"
            }
            (Self::English, SelectionUrlError::Unresolvable) => {
                "One or more selected files or folders could not be located. Please select local files or folders and try again."
            }
            (Self::SimplifiedChinese, SelectionUrlError::Unresolvable) => {
                "无法定位所选文件或文件夹。请选择本地文件或文件夹后重试。"
            }
            (_, SelectionUrlError::Malformed) => self.invalid_selection_paths_text(),
        }
    }

    pub const fn admission_error(self, error: AdmissionError) -> &'static str {
        match (self, error) {
            (_, AdmissionError::InvalidSelection(selection)) => match selection {
                SelectionError::Intent(error) => self.intent_validation_error(error),
                SelectionError::RequestTooLarge => self.share_selection_too_large_text(),
                SelectionError::NonUnicodePath => match self {
                    Self::English => {
                        "A selected path cannot be represented as Unicode. Rename the file or folder and try again."
                    }
                    Self::SimplifiedChinese => {
                        "所选路径无法用 Unicode 表示，请重命名文件或文件夹后重试。"
                    }
                },
            },
            (Self::English, AdmissionError::Closing) => {
                "WindShare is closing. Try again in a moment."
            }
            (Self::SimplifiedChinese, AdmissionError::Closing) => {
                "WindShare 正在关闭，请稍后重试。"
            }
            (Self::English, AdmissionError::HostClosed) => {
                "WindShare has stopped. Restart WindShare and try again."
            }
            (Self::SimplifiedChinese, AdmissionError::HostClosed) => {
                "WindShare 已停止运行，请重启 WindShare 后重试。"
            }
            (Self::English, AdmissionError::IntentConflict) => {
                "This share request conflicts with a different selection. Retry the share."
            }
            (Self::SimplifiedChinese, AdmissionError::IntentConflict) => {
                "该分享请求与已有选择冲突，请重新发起分享。"
            }
            (Self::English, AdmissionError::ShareLimitReached) => {
                "Share limit reached; restart WindShare after stopping shares."
            }
            (Self::SimplifiedChinese, AdmissionError::ShareLimitReached) => {
                "分享数量已达上限，请停止部分分享并重启 WindShare。"
            }
        }
    }

    pub const fn repeat_error(self, error: RepeatError) -> &'static str {
        match (self, error) {
            (Self::English, RepeatError::SourceNotFound) => {
                "The original selection is no longer available. Choose the files again."
            }
            (Self::SimplifiedChinese, RepeatError::SourceNotFound) => {
                "未找到原始分享选择，请重新选择文件。"
            }
            (_, RepeatError::Admission(error)) => self.admission_error(error),
        }
    }

    pub const fn submission_error(self, error: SubmissionError) -> &'static str {
        match (self, error) {
            (Self::English, SubmissionError::Starting) => "WindShare is starting",
            (Self::SimplifiedChinese, SubmissionError::Starting) => "WindShare 正在启动",
            (_, SubmissionError::ApplicationClosing) => {
                self.admission_error(AdmissionError::Closing)
            }
            (Self::English, SubmissionError::TooManyRequests) => {
                "WindShare is handling too many requests. Try again shortly."
            }
            (Self::SimplifiedChinese, SubmissionError::TooManyRequests) => {
                "WindShare 正在处理的请求过多，请稍后重试。"
            }
            (_, SubmissionError::Admission(error)) => self.admission_error(error),
        }
    }

    pub fn command_failure(
        self,
        notice: CommandNotice<'_>,
        failure: &windshare_host::Failure,
        count: usize,
        transfer_name: Option<&str>,
    ) -> String {
        let detail = self.failure_message(failure);
        match (notice, self, count) {
            (CommandNotice::PreviousDownload, Self::English, 1) => {
                format!("A download from a previous share didn’t start. {detail}")
            }
            (CommandNotice::PreviousDownload, Self::SimplifiedChinese, 1) => {
                format!("上一个分享的下载未启动。{detail}")
            }
            (CommandNotice::PreviousDownload, Self::English, _) => {
                format!("{count} downloads from a previous share didn’t start. {detail}")
            }
            (CommandNotice::PreviousDownload, Self::SimplifiedChinese, _) => {
                format!("上一个分享的 {count} 项下载未启动。{detail}")
            }
            (CommandNotice::CheckedDownload, Self::English, 1) => {
                format!("Download of the selected items didn’t start. {detail}")
            }
            (CommandNotice::CheckedDownload, Self::SimplifiedChinese, 1) => {
                format!("所选项目的下载未启动。{detail}")
            }
            (CommandNotice::CheckedDownload, Self::English, _) => {
                format!("{count} downloads of selected items didn’t start. {detail}")
            }
            (CommandNotice::CheckedDownload, Self::SimplifiedChinese, _) => {
                format!("有 {count} 次勾选下载未启动。{detail}")
            }
            (CommandNotice::Download, Self::English, 1) => {
                format!("Download didn’t start. {detail}")
            }
            (CommandNotice::Download, Self::SimplifiedChinese, 1) => {
                format!("下载未启动。{detail}")
            }
            (CommandNotice::Download, Self::English, _) => {
                format!("{count} downloads didn’t start. {detail}")
            }
            (CommandNotice::Download, Self::SimplifiedChinese, _) => {
                format!("{count} 项下载未启动。{detail}")
            }
            (CommandNotice::TransferDownload(_), _, _) => {
                match (self, transfer_name.map(Self::safe_display_name)) {
                    (Self::English, Some(name)) => {
                        format!("Download of “{name}” didn’t start. {detail}")
                    }
                    (Self::SimplifiedChinese, Some(name)) => {
                        format!("“{name}”的下载未启动。{detail}")
                    }
                    (Self::English, None) => {
                        format!("A download in Transfers didn’t start. {detail}")
                    }
                    (Self::SimplifiedChinese, None) => format!("传输列表中的下载未启动。{detail}"),
                }
            }
            (CommandNotice::Operation, _, 1) => detail,
            (CommandNotice::Operation, Self::English, _) => {
                format!("{count} operations failed. {detail}")
            }
            (CommandNotice::Operation, Self::SimplifiedChinese, _) => {
                format!("{count} 项操作失败。{detail}")
            }
        }
    }

    pub fn error_message(self, error: &ErrorMessage) -> String {
        match error {
            ErrorMessage::SelectionUrl(error) => self.selection_url_error(*error).to_owned(),
            ErrorMessage::IntentValidation(error) => {
                self.intent_validation_error(*error).to_owned()
            }
            ErrorMessage::Submission(error) => self.submission_error(*error).to_owned(),
            ErrorMessage::Repeat(error) => self.repeat_error(*error).to_owned(),
            ErrorMessage::Text(text) => self.text(*text).to_owned(),
            ErrorMessage::Raw(message) => message.clone(),
        }
    }
}
