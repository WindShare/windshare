use gpui::{Window, px};

pub const MAX_PAGE_WIDTH: f32 = 960.;
pub const TITLEBAR_HEIGHT: f32 = 40.;
pub const STATUSBAR_HEIGHT: f32 = 40.;
pub const fn page_gutter(compact: bool) -> f32 {
    if compact { 28. } else { 48. }
}

const SHORT_WINDOW_HEIGHT: f32 = 800.;

#[derive(Clone, Copy)]
pub enum FlowLayout {
    Compact,
    Roomy,
}

impl FlowLayout {
    pub fn for_window(window: &Window) -> Self {
        if window.viewport_size().height < px(SHORT_WINDOW_HEIGHT) {
            Self::Compact
        } else {
            Self::Roomy
        }
    }
    pub const fn page_top(self) -> f32 {
        match self {
            Self::Compact => 24.,
            Self::Roomy => 40.,
        }
    }
    pub const fn panel_padding(self) -> f32 {
        match self {
            Self::Compact => 24.,
            Self::Roomy => 30.,
        }
    }
    pub const fn stage_height(self) -> f32 {
        match self {
            Self::Compact => 360.,
            Self::Roomy => 384.,
        }
    }
    pub const fn scene_scale(self) -> f32 {
        match self {
            Self::Compact => 0.72,
            Self::Roomy => 1.,
        }
    }
}
