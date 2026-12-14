use crate::preferences::{PreferenceChoice, preference_path, read_choice};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Language {
    English,
    SimplifiedChinese,
}

impl Language {
    pub fn from_system_locale(locale: Option<&str>) -> Self {
        let language = locale
            .unwrap_or_default()
            .split(['-', '_', '.', '@'])
            .next();
        if language.is_some_and(|language| language.eq_ignore_ascii_case("zh")) {
            Self::SimplifiedChinese
        } else {
            Self::English
        }
    }

    pub const fn code(self) -> &'static str {
        match self {
            Self::English => "en",
            Self::SimplifiedChinese => "zh-CN",
        }
    }

    pub fn load() -> Self {
        let path = preference_path(LanguageChoice::KEY);
        let choice = read_choice::<LanguageChoice>(path.as_deref()).unwrap_or_default();
        let system_locale = sys_locale::get_locale();
        let language = choice.resolve(Self::from_system_locale(system_locale.as_deref()));
        tracing::info!(
            operation = "desktop.language.resolved",
            session = std::process::id(),
            language = language.code(),
            ?system_locale,
        );
        language
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum LanguageChoice {
    #[default]
    System,
    Language(Language),
}

impl LanguageChoice {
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
