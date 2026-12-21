use super::{
    Bounds, ContentMask, Entity, INPUT_FONT_SIZE, INPUT_LINE_HEIGHT, Input, IntoElement, Pixels,
    ShapedLine, SharedString, Styled, TextAlign, TextRun, Theme, Window, canvas, fill, point, px,
    size,
};

const CARET_WIDTH: f32 = 1.5;
const CARET_HEIGHT: f32 = 22.;
const CARET_TOP_INSET: f32 = 2.;
/// Right-edge clearance keeping the full caret quad inside the clipped text area,
/// including at fractional display scales.
const CARET_TRAIL_MARGIN: f32 = 2.;
/// Fraction of usable viewport width revealed when keyboard edits or navigation
/// approach a scrolled edge, capped so wide fields do not jump excessively.
const REVEAL_VIEWPORT_RATIO: f32 = 0.25;
const MAX_REVEAL_WIDTH: f32 = 96.;
/// Distance from a scrolled edge at which keyboard edits/navigation proactively
/// pull neighboring characters into view so users are never backspacing blind.
const EDGE_LOOKAHEAD: f32 = 16.;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum ScrollRequest {
    /// Clamp scroll to content bounds and keep the caret minimally visible
    /// without jumping (used for pointer interaction, resizes, and idle repaints).
    Minimal,
    /// Reveal contextual characters past scrolled edges after keyboard navigation
    /// or text mutations.
    RevealContext,
}

pub(super) fn resolve_scroll(
    current: f32,
    caret: f32,
    content_width: f32,
    viewport_width: f32,
    request: ScrollRequest,
) -> f32 {
    let usable_width = viewport_width - CARET_TRAIL_MARGIN;
    if content_width <= 0. || usable_width <= 0. {
        return 0.;
    }
    let max_scroll = (content_width - usable_width).max(0.);
    if max_scroll == 0. {
        return 0.;
    }

    let caret = caret.clamp(0., content_width);
    let scroll = current.clamp(0., max_scroll);
    let next = match request {
        ScrollRequest::Minimal => {
            if caret < scroll {
                caret
            } else if caret > scroll + usable_width {
                caret - usable_width
            } else {
                scroll
            }
        }
        ScrollRequest::RevealContext => {
            let reveal = (usable_width * REVEAL_VIEWPORT_RATIO).min(MAX_REVEAL_WIDTH);
            let lookahead = EDGE_LOOKAHEAD.min(reveal);
            if scroll > 0. && caret < scroll + lookahead {
                (caret - reveal).max(0.)
            } else if scroll < max_scroll && caret > scroll + usable_width - lookahead {
                caret - usable_width + reveal
            } else if caret > scroll + usable_width {
                caret - usable_width
            } else {
                scroll
            }
        }
    };
    next.clamp(0., max_scroll)
}

fn shape(
    field: &Input,
    bounds: Bounds<Pixels>,
    theme: Theme,
    window: &Window,
) -> (ShapedLine, Pixels) {
    let style = window.text_style();
    let text: SharedString = if field.value.is_empty() {
        field.placeholder.clone()
    } else {
        field.display_value().into()
    };
    let run = TextRun {
        len: text.len(),
        font: style.font(),
        color: if field.value.is_empty() || field.disabled {
            theme.muted_text()
        } else {
            style.color
        },
        background_color: None,
        underline: None,
        strikethrough: None,
    };
    let line = window
        .text_system()
        .shape_line(text, px(INPUT_FONT_SIZE), &[run], None);
    let scroll = if field.value.is_empty() {
        px(0.)
    } else {
        let caret = line.x_for_index(field.display_offset(field.cursor));
        px(resolve_scroll(
            f32::from(field.scroll),
            f32::from(caret),
            f32::from(line.width()),
            f32::from(bounds.size.width),
            field.scroll_request,
        ))
    };
    (line, scroll)
}

pub(super) fn text_canvas(input: Entity<Input>) -> impl IntoElement {
    let layout_input = input.clone();
    canvas(
        move |bounds, window, cx| {
            let theme = Theme::current(window, cx);
            shape(layout_input.read(cx), bounds, theme, window)
        },
        move |bounds, (line, scroll), window, cx| {
            let theme = Theme::current(window, cx);
            let field = input.read(cx);
            let accent_color = field.accent_color(theme);
            let selection_color = field.selection_color(theme);
            let selected = field.selection();
            let selection =
                field.display_offset(selected.start)..field.display_offset(selected.end);
            let focused = !field.disabled && field.focus.is_focused(window);
            let cursor = field.display_offset(field.cursor);
            let marked = field
                .marked
                .as_ref()
                .filter(|_| !field.disabled)
                .map(|range| field.display_offset(range.start)..field.display_offset(range.end));
            let origin = point(bounds.left() - scroll, bounds.top());
            if !field.disabled {
                window.handle_input(
                    &field.focus,
                    super::ElementInputHandler::new(bounds, input.clone()),
                    cx,
                );
            }
            // The outer input box's overflow mask only insets borders, not horizontal
            // padding. Clip text, selection, caret, and IME marks to the inner content box.
            window.with_content_mask(Some(ContentMask { bounds }), |window| {
                if focused && !selection.is_empty() {
                    window.paint_quad(fill(
                        Bounds::from_corners(
                            point(origin.x + line.x_for_index(selection.start), bounds.top()),
                            point(origin.x + line.x_for_index(selection.end), bounds.bottom()),
                        ),
                        selection_color,
                    ));
                }
                let _ = line.paint(
                    origin,
                    px(INPUT_LINE_HEIGHT),
                    TextAlign::Left,
                    None,
                    window,
                    cx,
                );
                if focused && selection.is_empty() {
                    window.paint_quad(fill(
                        Bounds::new(
                            point(
                                origin.x + line.x_for_index(cursor),
                                bounds.top() + px(CARET_TOP_INSET),
                            ),
                            size(px(CARET_WIDTH), px(CARET_HEIGHT)),
                        ),
                        accent_color,
                    ));
                }
                if let Some(marked) = &marked {
                    window.paint_quad(fill(
                        Bounds::from_corners(
                            point(
                                origin.x + line.x_for_index(marked.start),
                                bounds.bottom() - px(1.),
                            ),
                            point(origin.x + line.x_for_index(marked.end), bounds.bottom()),
                        ),
                        accent_color,
                    ));
                }
            });
            input.update(cx, |field, _| {
                field.layout = Some(line);
                field.bounds = Some(bounds);
                field.scroll = scroll;
                field.scroll_request = ScrollRequest::Minimal;
            });
        },
    )
    .w_full()
    .h(px(INPUT_LINE_HEIGHT))
}
