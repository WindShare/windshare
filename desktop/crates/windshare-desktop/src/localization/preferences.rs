use super::Language;
use crate::preferences::{Preference, PreferenceChoice};
#[cfg(any(target_os = "macos", test))]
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

#[cfg(any(target_os = "macos", test))]
const LANGUAGE_ENGLISH_CODE: u8 = 0;
#[cfg(any(target_os = "macos", test))]
const LANGUAGE_SIMPLIFIED_CHINESE_CODE: u8 = 1;

#[cfg(any(target_os = "macos", test))]
const fn encode_language(language: Language) -> u8 {
    match language {
        Language::English => LANGUAGE_ENGLISH_CODE,
        Language::SimplifiedChinese => LANGUAGE_SIMPLIFIED_CHINESE_CODE,
    }
}

#[cfg(any(target_os = "macos", test))]
const fn decode_language(raw: u8) -> Language {
    match raw {
        LANGUAGE_SIMPLIFIED_CHINESE_CODE => Language::SimplifiedChinese,
        _ => Language::English,
    }
}

/// Cloneable, lock-free view of the resolved desktop language for OS callbacks
/// (such as macOS `NSServices`) that run outside GPUI's `App` context.
#[cfg(any(target_os = "macos", test))]
#[derive(Clone, Debug)]
pub struct ActiveLanguage(Arc<AtomicU8>);

#[cfg(any(target_os = "macos", test))]
impl ActiveLanguage {
    pub fn new(language: Language) -> Self {
        Self(Arc::new(AtomicU8::new(encode_language(language))))
    }

    pub fn get(&self) -> Language {
        decode_language(self.0.load(Ordering::Acquire))
    }

    fn set(&self, language: Language) {
        self.0.store(encode_language(language), Ordering::Release);
    }
}

pub struct LanguageSettings {
    pub preference: Preference<LanguageChoice>,
    system: Language,
    #[cfg(any(target_os = "macos", test))]
    active: ActiveLanguage,
}

impl LanguageSettings {
    // On macOS (and tests) this allocates the shared `ActiveLanguage` atomic handle;
    // keep a uniform non-const constructor across platforms.
    #[allow(clippy::missing_const_for_fn)]
    pub fn new(preference: Preference<LanguageChoice>, system: Language) -> Self {
        #[cfg(any(target_os = "macos", test))]
        let active = ActiveLanguage::new(preference.choice.resolve(system));
        Self {
            preference,
            system,
            #[cfg(any(target_os = "macos", test))]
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

    #[cfg(any(target_os = "macos", test))]
    pub fn active(&self) -> ActiveLanguage {
        self.active.clone()
    }

    pub fn select(&mut self, choice: LanguageChoice) {
        self.preference.select(choice);
        #[cfg(any(target_os = "macos", test))]
        self.active.set(self.language());
    }
}

#[cfg(test)]
#[path = "preferences_tests.rs"]
mod tests;
