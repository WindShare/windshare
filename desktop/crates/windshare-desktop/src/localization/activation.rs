use super::Language;
use crate::{feedback::ErrorMessage, live::SubmissionError};
#[cfg(any(target_os = "macos", test))]
use windshare_activation::SelectionUrlError;

#[cfg(test)]
#[path = "activation_tests.rs"]
mod tests;

impl Language {
    #[cfg(any(target_os = "macos", test))]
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
            (Self::English, SelectionUrlError::Malformed) => {
                "One or more selected file paths are invalid. Please select local files or folders and try again."
            }
            (Self::SimplifiedChinese, SelectionUrlError::Malformed) => {
                "所选文件路径无效。请选择有效的本地文件或文件夹后重试。"
            }
        }
    }

    pub fn submission_error(self, error: &SubmissionError) -> String {
        match (self, error) {
            (Self::English, SubmissionError::Starting) => "WindShare is starting".to_owned(),
            (Self::SimplifiedChinese, SubmissionError::Starting) => "WindShare 正在启动".to_owned(),
            (Self::English, SubmissionError::Closing) => "WindShare is closing".to_owned(),
            (Self::SimplifiedChinese, SubmissionError::Closing) => "WindShare 正在关闭".to_owned(),
            (Self::English, SubmissionError::TooManyRequests) => {
                "WindShare is handling too many requests. Try again shortly.".to_owned()
            }
            (Self::SimplifiedChinese, SubmissionError::TooManyRequests) => {
                "WindShare 正在处理的请求过多，请稍后重试。".to_owned()
            }
            (_, SubmissionError::Rejected(message)) => message.clone(),
        }
    }

    pub fn error_message(self, error: &ErrorMessage) -> String {
        match error {
            #[cfg(any(target_os = "macos", test))]
            ErrorMessage::SelectionUrl(error) => self.selection_url_error(*error).to_owned(),
            ErrorMessage::Submission(error) => self.submission_error(error),
            ErrorMessage::Text(text) => self.text(*text).to_owned(),
            ErrorMessage::Raw(message) => message.clone(),
        }
    }
}
