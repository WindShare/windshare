mod appearance;
pub use appearance::{ThemePreference, observe_theme};

mod artwork;
mod assets;
mod button;
mod focus;
mod icons;
pub use focus::advance_focus;
mod input;
mod primitives;
mod prompt;
pub use prompt::dismiss_prompts;
mod qr_code;
mod surface;
mod theme;
mod typography;
mod window_controls;
pub use surface::{ProgressMotion, rounded_surface, smooth_progress_fraction};

pub use artwork::{VectorArtwork, VectorSprite};
pub use assets::Assets;
pub use button::{Button, ButtonStyle, COMPACT_BUTTON_HEIGHT, LARGE_BUTTON_HEIGHT, text_tooltip};
pub use icons::{Icon, icon};
pub use input::{Input, InputEvent};
pub use primitives::*;
pub use qr_code::{QrCodeError, QrCodeImage, QrGrid};
pub use theme::*;
pub use typography::{
    FONT, INPUT_FONT_SIZE, INPUT_LINE_HEIGHT, MONO_FONT, UI_FONT, tabular_figures,
};
pub use window_controls::{toggle_window_maximize, window_drag_area};

/// # Panics
/// Panics if the platform text system cannot register the bundled font.
pub fn init(cx: &mut gpui::App) {
    use std::borrow::Cow;
    cx.set_global(ThemePreference::default());
    // Keep confirmations inside the themed window on every platform; native
    // warning dialogs otherwise introduce system styling and alert sounds.
    cx.set_global(prompt::ActivePrompts::default());
    cx.set_prompt_builder(prompt::render_prompt);
    cx.text_system()
        .add_fonts(vec![Cow::Borrowed(include_bytes!(
            "../assets/fonts/Manrope.ttf"
        ))])
        .expect("bundled Manrope font must load");
}
