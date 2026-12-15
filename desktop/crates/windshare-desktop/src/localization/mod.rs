mod activation;
mod bytes;
mod catalog;
mod config_failure;
mod display_text;
mod engine_failure;
mod formatting;
mod locale;
mod omissions;
mod preferences;
mod receive;
mod startup;
mod view;

pub use activation::activation_failure;
pub use bytes::{
    format_byte_progress, format_bytes, format_bytes_compact_floor, format_bytes_floor, format_rate,
};
pub use catalog::Text;
pub use locale::{Language, LanguageChoice};
pub use omissions::OmissionExample;
#[cfg_attr(
    not(any(target_os = "macos", test)),
    expect(
        unused_imports,
        reason = "re-exported for macOS NSServices registration and cross-platform unit tests"
    )
)]
pub use preferences::ActiveLanguage;
pub use preferences::LanguageSettings;
#[cfg(windows)]
pub use startup::localize_failure;

impl Language {
    pub const fn native_name(self) -> &'static str {
        match self {
            Self::English => "English",
            Self::SimplifiedChinese => "简体中文",
        }
    }
}

impl gpui::Global for LanguageSettings {}

pub fn language(cx: &gpui::App) -> Language {
    cx.global::<LanguageSettings>().language()
}
