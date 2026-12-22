use crate::{Icon, RADIUS, Theme, Tone, icon, text_tooltip, typography::ControlText};
use gpui::{
    Div, ElementId, FontWeight, Pixels, Point, Role, SharedString, Size, Stateful,
    StatefulInteractiveElement, StyleRefinement, Styled, Svg, Toggled, Transformation, Window, div,
    prelude::*, px, size, svg,
};

const LONG_TITLE_TOOLTIP_COLUMNS: usize = 24;
const LONG_NAME_TOOLTIP_COLUMNS: usize = 20;

// Approximate Latin columns so short labels don't repeat themselves on hover.
fn display_width_columns(text: &str) -> usize {
    text.chars()
        .map(|ch| if ch.is_ascii() { 1 } else { 2 })
        .sum()
}

pub fn needs_filename_tooltip(name: &str) -> bool {
    display_width_columns(name) > LONG_NAME_TOOLTIP_COLUMNS
}

pub fn vector_sprite(
    path: impl Into<SharedString>,
    native_size: Size<Pixels>,
    center: Point<Pixels>,
    scale: f32,
) -> Svg {
    // GPUI's SVG atlas is keyed by raster size. Animate a GPU transform so every
    // intermediate scale reuses the same texture, including on the first playback.
    svg()
        .path(path)
        .absolute()
        .left_0()
        .top_0()
        .w(native_size.width)
        .h(native_size.height)
        .with_transformation(Transformation::scale(size(scale, scale)).with_translation(
            center - gpui::point(native_size.width / 2., native_size.height / 2.),
        ))
}

pub fn row() -> Div {
    div().flex().items_center()
}
pub fn column() -> Div {
    div().flex().flex_col()
}

/// Applies hover styling on a stateful element and clears stale hover highlights if the
/// element mounted or scrolled under a stationary pointer before the pointer moved away.
///
/// `gpui-pre 0.3.11` only notifies views on `.hover(...)` transitions for elements with
/// an `ElementId` (stateless `Div`s silently skip hover invalidation) and does not sync
/// `.hover(...)`'s internal state during paint. Constraining this to stateful elements
/// prevents stateless hover bugs at compile time, while comparing against the render-time
/// pointer position avoids redundant redraws when content scrolls past a stationary cursor.
pub trait StatefulHover: StatefulInteractiveElement + Styled + Sized {
    #[must_use]
    fn hover_tracked(
        self,
        window: &Window,
        hover: impl FnOnce(StyleRefinement) -> StyleRefinement,
    ) -> Self {
        let rendered_at = window.mouse_position();
        self.hover(hover).on_hover(move |&hovered, window, _| {
            if !hovered && (window.mouse_position() != rendered_at || !window.is_window_hovered()) {
                window.refresh();
            }
        })
    }
}

impl<E: StatefulInteractiveElement + Styled> StatefulHover for E {}

impl Theme {
    pub fn label(self, text: impl Into<SharedString>, size: f32) -> Div {
        div()
            .text_size(px(size))
            .text_color(self.text())
            .child(text.into())
    }
    pub fn caption(self, text: impl Into<SharedString>) -> Div {
        self.label(text, 14.).text_color(self.muted_text())
    }
    pub fn heading(self, text: impl Into<SharedString>, size: f32) -> Div {
        self.label(text, size).font_weight(FontWeight::BOLD)
    }
    pub fn truncated_heading(
        self,
        id: impl Into<ElementId>,
        text: impl Into<SharedString>,
        size: f32,
    ) -> Stateful<Div> {
        let text = text.into();
        let long = display_width_columns(&text) > LONG_TITLE_TOOLTIP_COLUMNS;
        self.heading(text.clone(), size)
            .id(id)
            .min_w_0()
            .truncate()
            .when(long, |node| node.tooltip(text_tooltip(text)))
    }
    pub fn card(self) -> Div {
        column()
            .rounded(px(RADIUS))
            .bg(self.surface())
            .border_1()
            .border_color(self.border())
    }
    pub fn badge(self, text: impl Into<SharedString>, tone: Tone) -> Div {
        const HEIGHT: f32 = 28.;
        const PADDING: f32 = 10.;
        const RADIUS: f32 = 6.;

        ControlText::Status.apply(
            row()
                .justify_center()
                .flex_shrink_0()
                .px(px(PADDING))
                .h(px(HEIGHT))
                .rounded(px(RADIUS))
                .bg(tone.surface(self))
                .text_color(tone.text(self))
                .child(text.into()),
        )
    }
    pub fn dot(self, tone: Tone) -> Div {
        div()
            .size(px(6.))
            .rounded_full()
            .bg(tone.text(self))
            .flex_shrink_0()
    }
    pub fn icon_tile(self, symbol: Icon, tone: Tone, size: f32) -> Div {
        row()
            .justify_center()
            .size(px(size))
            .flex_shrink_0()
            .rounded(px(size * 0.28))
            .bg(tone.surface(self))
            .text_color(tone.text(self))
            .child(icon(symbol, size * 0.44).text_color(tone.text(self)))
    }
    pub fn progress(self, value: f32, tone: Tone) -> Div {
        const HEIGHT: f32 = 5.;
        div()
            .relative()
            .h(px(HEIGHT))
            .w_full()
            .rounded_full()
            .bg(tone.surface(self))
            .overflow_hidden()
            .child(crate::surface::progress_fill(
                value,
                px(HEIGHT / 2.),
                tone.accent(self),
            ))
    }
    pub fn smooth_progress(
        self,
        motion: crate::surface::ProgressMotion,
        tone: Tone,
        reduced_motion: bool,
    ) -> Div {
        const HEIGHT: f32 = 5.;
        div()
            .relative()
            .h(px(HEIGHT))
            .w_full()
            .rounded_full()
            .bg(tone.surface(self))
            .overflow_hidden()
            .child(crate::surface::progress_motion_fill(
                motion,
                px(HEIGHT / 2.),
                tone.accent(self),
                reduced_motion,
            ))
    }
    /// Full-width border-aligned progress strip for unified action bars without vertical shift.
    pub fn edge_progress(
        self,
        motion: crate::surface::ProgressMotion,
        tone: Tone,
        reduced_motion: bool,
    ) -> Div {
        const HEIGHT: f32 = 3.;
        div()
            .relative()
            .h(px(HEIGHT))
            .w_full()
            .bg(tone.surface(self).opacity(0.8))
            .overflow_hidden()
            .child(crate::surface::progress_motion_fill(
                motion,
                px(HEIGHT / 2.),
                tone.accent(self),
                reduced_motion,
            ))
    }
    pub fn indeterminate_progress(self, tone: Tone, reduced_motion: bool) -> Div {
        const HEIGHT: f32 = 5.;
        div()
            .relative()
            .h(px(HEIGHT))
            .w_full()
            .rounded_full()
            .bg(tone.surface(self))
            .overflow_hidden()
            .child(crate::surface::indeterminate_progress_fill(
                px(HEIGHT / 2.),
                tone.accent(self),
                reduced_motion,
            ))
    }
    /// Thin border-aligned indeterminate indicator for in-place loading without layout shift.
    pub fn indeterminate_hairline(self, tone: Tone, reduced_motion: bool) -> Div {
        const HEIGHT: f32 = 2.;
        div()
            .relative()
            .h(px(HEIGHT))
            .w_full()
            .bg(tone.surface(self).opacity(0.6))
            .overflow_hidden()
            .child(crate::surface::indeterminate_progress_fill(
                px(HEIGHT / 2.),
                tone.accent(self),
                reduced_motion,
            ))
    }
    pub fn separator(self) -> Div {
        div().w_full().h(px(1.)).bg(self.border()).flex_shrink_0()
    }

    pub fn toggle(self, id: impl Into<ElementId>, checked: bool, enabled: bool) -> Stateful<Div> {
        row()
            .id(id)
            .role(Role::Switch)
            .aria_toggled(if checked {
                Toggled::True
            } else {
                Toggled::False
            })
            .w(px(36.))
            .h(px(21.))
            .px(px(3.))
            .rounded_full()
            .bg(self.switch_track(checked))
            .when(checked, gpui::Styled::justify_end)
            .when(!enabled, |el| el.opacity(0.45).cursor_not_allowed())
            .when(enabled, |el| {
                el.cursor_pointer()
                    .focusable()
                    .tab_index(0)
                    .focus_visible(|s| {
                        s.shadow(vec![gpui::BoxShadow {
                            color: self.focus_ring(),
                            offset: gpui::point(px(0.), px(0.)),
                            blur_radius: px(0.),
                            spread_radius: px(2.),
                            inset: false,
                        }])
                    })
                    .hover(|s| s.opacity(0.85))
            })
            .child(
                div()
                    .size(px(15.))
                    .rounded_full()
                    .bg(self.switch_thumb(checked)),
            )
    }
    pub fn section_header(self, title: &str, meta: &str) -> Div {
        row()
            .justify_between()
            .child(self.heading(title.to_owned(), 17.))
            .child(self.caption(meta.to_owned()))
    }
    pub fn avatar(self, initials: &str, tone: Tone, size: f32) -> Div {
        row()
            .size(px(size))
            .justify_center()
            .rounded_full()
            .bg(tone.surface(self))
            .text_color(tone.text(self))
            .text_size(px(size * 0.32))
            .font_weight(FontWeight::BOLD)
            .child(initials.to_owned())
    }
}
