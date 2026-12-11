use super::Language;
use crate::preferences::{Preference, PreferenceChoice};
use std::sync::{
    Arc,
    atomic::{AtomicU8, Ordering},
};

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum LanguageChoice {
    #[default]
    System,
    Language(Language),
}

impl LanguageChoice {
    pub const ALL: [Self; 3] = [
        Self::System,
        Self::Language(Language::SimplifiedChinese),
        Self::Language(Language::English),
    ];

    pub const fn resolve(self, system: Language) -> Language {
        match self {
            Self::System => system,
            Self::Language(language) => language,
        }
    }
}

impl PreferenceChoice for LanguageChoice {
    const KEY: &'static str = "language";

    fn code(self) -> &'static str {
        match self {
            Self::System => "system",
            Self::Language(language) => language.code(),
        }
    }

    fn parse(value: &str) -> Option<Self> {
        match value {
            "system" => Some(Self::System),
            "en" => Some(Self::Language(Language::English)),
            "zh-CN" => Some(Self::Language(Language::SimplifiedChinese)),
            _ => None,
        }
    }
}

const LANGUAGE_ENGLISH_CODE: u8 = 0;
const LANGUAGE_SIMPLIFIED_CHINESE_CODE: u8 = 1;

const fn encode_language(language: Language) -> u8 {
    match language {
        Language::English => LANGUAGE_ENGLISH_CODE,
        Language::SimplifiedChinese => LANGUAGE_SIMPLIFIED_CHINESE_CODE,
    }
}

/// Cloneable, lock-free view of the resolved desktop language for OS callbacks
/// (such as macOS `NSServices`) that run outside GPUI's `App` context.
#[derive(Clone, Debug)]
pub struct ActiveLanguage(Arc<AtomicU8>);

impl ActiveLanguage {
    pub fn new(language: Language) -> Self {
        Self(Arc::new(AtomicU8::new(encode_language(language))))
    }

    #[cfg_attr(
        not(any(target_os = "macos", test)),
        expect(
            dead_code,
            reason = "read outside GPUI only by macOS NSServices callbacks today; kept cross-platform so LanguageSettings has one layout"
        )
    )]
    pub fn get(&self) -> Language {
        match self.0.load(Ordering::Acquire) {
            LANGUAGE_SIMPLIFIED_CHINESE_CODE => Language::SimplifiedChinese,
            _ => Language::English,
        }
    }

    fn set(&self, language: Language) {
        self.0.store(encode_language(language), Ordering::Release);
    }
}

pub struct LanguageSettings {
    pub preference: Preference<LanguageChoice>,
    system: Language,
    active: ActiveLanguage,
}

impl LanguageSettings {
    pub fn new(preference: Preference<LanguageChoice>, system: Language) -> Self {
        let active = ActiveLanguage::new(preference.choice.resolve(system));
        Self {
            preference,
            system,
            active,
        }
    }

    pub fn load() -> Self {
        let system_locale = sys_locale::get_locale();
        let system = Language::from_system_locale(system_locale.as_deref());
        let settings = Self::new(Preference::load(), system);
        tracing::info!(
            operation = "desktop.language.resolved",
            session = std::process::id(),
            language = settings.language().code(),
            ?system_locale,
        );
        settings
    }

    pub const fn language(&self) -> Language {
        self.preference.choice.resolve(self.system)
    }

    #[cfg_attr(
        not(any(target_os = "macos", test)),
        expect(
            dead_code,
            reason = "consumed only by macOS NSServices registration today; kept cross-platform so LanguageSettings has one layout"
        )
    )]
    pub fn active(&self) -> ActiveLanguage {
        self.active.clone()
    }

    pub fn select(&mut self, choice: LanguageChoice) {
        self.preference.select(choice);
        self.active.set(self.language());
    }
}

#[cfg(test)]
#[path = "preferences_tests.rs"]
mod tests;
