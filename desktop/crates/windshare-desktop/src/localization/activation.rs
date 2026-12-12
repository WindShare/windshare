use super::{Language, LanguageSettings};
use crate::{feedback::ErrorMessage, live::SubmissionError};
use windshare_activation::{
    IntentValidationError, macos::SelectionUrlError, protocol::EncodeError,
};
use windshare_host::{AdmissionError, RepeatError, SelectionError};

#[cfg(test)]
#[path = "activation_tests.rs"]
mod tests;

// Secondary processes have no window or active language. Only read preferences
// when an error needs localizing, never on a successful handoff.
pub fn activation_failure(error: &(dyn std::error::Error + 'static)) -> String {
    if let Some(reason) = error.downcast_ref::<SelectionUrlError>() {
        return LanguageSettings::load()
            .language()
            .selection_url_error(*reason)
            .to_owned();
    }
    if let Some(reason) = error.downcast_ref::<EncodeError>() {
        return match (LanguageSettings::load().language(), reason) {
            (Language::English, _) => reason.to_string(),
            (Language::SimplifiedChinese, EncodeError::TooLarge { .. }) => {
                "所选文件和文件夹的路径总长度超出限制，请减少选择数量后重试。".to_owned()
            }
            (Language::SimplifiedChinese, EncodeError::Serialize(_)) => {
                "无法编码分享请求。".to_owned()
            }
        };
    }
    error.to_string()
}

impl Language {
    const fn share_selection_too_large_text(self) -> &'static str {
        match self {
            Self::English => {
                "This selection is too large. Select fewer files or folders and try again."
            }
            Self::SimplifiedChinese => "所选内容超出限制，请减少文件或文件夹数量后重试。",
        }
    }

    const fn invalid_selection_paths_text(self) -> &'static str {
        match self {
            Self::English => {
                "One or more selected file paths are invalid. Please select local files or folders and try again."
            }
            Self::SimplifiedChinese => "所选文件路径无效。请选择有效的本地文件或文件夹后重试。",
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

    pub const fn intent_validation_error(self, error: IntentValidationError) -> &'static str {
        match (self, error) {
            (Self::English, IntentValidationError::Empty) => "Select at least one file or folder.",
            (Self::SimplifiedChinese, IntentValidationError::Empty) => {
                "请至少选择一个文件或文件夹。"
            }
            (_, IntentValidationError::TooManyRoots) => self.share_selection_too_large_text(),
            (_, IntentValidationError::RelativePath) => self.invalid_selection_paths_text(),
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
            (Self::English, AdmissionError::Closing) => "WindShare is closing",
            (Self::SimplifiedChinese, AdmissionError::Closing) => "WindShare 正在关闭",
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
