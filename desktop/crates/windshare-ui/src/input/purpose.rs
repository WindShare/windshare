use super::Input;

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Purpose {
    Text,
    Password,
}

impl Input {
    pub const fn password(mut self) -> Self {
        self.purpose = Purpose::Password;
        self
    }
    pub(super) fn display_value(&self) -> String {
        match self.purpose {
            Purpose::Text => self.editing_text().to_owned(),
            Purpose::Password => "•".repeat(self.editing_text().chars().count()),
        }
    }
    pub(super) fn display_offset(&self, byte: usize) -> usize {
        match self.purpose {
            Purpose::Text => byte,
            Purpose::Password => self.editing_text()[..byte].chars().count() * "•".len(),
        }
    }
    pub(super) fn value_offset(&self, display: usize) -> usize {
        match self.purpose {
            Purpose::Text => display.min(self.editing_text().len()),
            Purpose::Password => self
                .editing_text()
                .char_indices()
                .nth(display / "•".len())
                .map_or_else(|| self.editing_text().len(), |(byte, _)| byte),
        }
    }
}
