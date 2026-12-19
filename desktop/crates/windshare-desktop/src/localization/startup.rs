//! Shared by the desktop runtime and the Windows bootstrap, which must be able
//! to report a failed share without loading the runtime or opening a window.
use super::locale::Language;
use std::error::Error;
#[cfg(windows)]
use windshare_activation::windows::share_target::AcquisitionError;
use windshare_activation::{IntentValidationError, MAX_SELECTED_ROOTS, protocol::EncodeError};

#[cfg(test)]
#[path = "startup_tests.rs"]
mod tests;

// A submitted selection is reported by the window. Before handoff there is
// no active language, so consult preferences only for a recognized failure.
pub fn localize_failure(error: &(dyn Error + 'static)) -> Option<String> {
    localize_with(error, Language::load)
}

fn localize_with(
    error: &(dyn Error + 'static),
    language: impl FnOnce() -> Language,
) -> Option<String> {
    #[cfg(any(windows, target_os = "linux", target_os = "macos"))]
    if let Some(reason @ windshare_activation::MissingReceipt::Share) = error.downcast_ref() {
        return Some(match language() {
            Language::English => reason.to_string(),
            Language::SimplifiedChinese => {
                "未能确认分享请求。重试前，请先查看 WindShare 中是否已有该分享。".to_owned()
            }
        });
    }
    #[cfg(windows)]
    if let Some(reason) = error.downcast_ref::<AcquisitionError>() {
        return Some(language().acquisition_error(*reason));
    }
    if let Some(reason) = error.downcast_ref::<IntentValidationError>() {
        let language = language();
        // At acquisition the count is known to be the problem. Keep the exact
        // limit distinct from the encoded request's byte budget.
        return Some(match (language, reason) {
            (Language::English, IntentValidationError::TooManyRoots) => reason.to_string(),
            (Language::SimplifiedChinese, IntentValidationError::TooManyRoots) => {
                format!("一次最多可选择 {MAX_SELECTED_ROOTS} 个文件或文件夹。")
            }
            _ => language.intent_validation_error(*reason).to_owned(),
        });
    }
    let reason = error.downcast_ref::<EncodeError>()?;
    Some(match (language(), reason) {
        (Language::English, _) => reason.to_string(),
        (Language::SimplifiedChinese, EncodeError::TooLarge { .. }) => {
            "所选文件和文件夹的路径总长度超出限制，请减少选择数量后重试。".to_owned()
        }
        (Language::SimplifiedChinese, EncodeError::Serialize(_)) => "无法编码分享请求。".to_owned(),
    })
}

impl Language {
    #[cfg(windows)]
    fn acquisition_error(self, error: AcquisitionError) -> String {
        const SAVE_LOCALLY: &str =
            "请先将所选内容保存到本地文件夹，再重新分享。也可以直接在文件资源管理器中选择文件。";
        match (self, error) {
            (Self::English, _) => error.to_string(),
            (Self::SimplifiedChinese, AcquisitionError::SaveLocally) => SAVE_LOCALLY.to_owned(),
            (Self::SimplifiedChinese, AcquisitionError::CloudPlaceholder) => {
                "所选内容尚未完整下载到此设备。请先下载到本地，再重新分享。".to_owned()
            }
            (Self::SimplifiedChinese, AcquisitionError::SourceTimeout) => {
                format!("来源应用未能及时提供文件。{SAVE_LOCALLY}")
            }
        }
    }

    pub(crate) const fn share_selection_too_large_text(self) -> &'static str {
        match self {
            Self::English => {
                "This selection is too large. Select fewer files or folders and try again."
            }
            Self::SimplifiedChinese => "所选内容超出限制，请减少文件或文件夹数量后重试。",
        }
    }

    pub(super) const fn invalid_selection_paths_text(self) -> &'static str {
        match self {
            Self::English => {
                "One or more selected file paths are invalid. Please select local files or folders and try again."
            }
            Self::SimplifiedChinese => "所选文件路径无效。请选择有效的本地文件或文件夹后重试。",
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
}
