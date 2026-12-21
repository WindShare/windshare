mod buffer;
mod commands;
mod editing;
mod navigation;
mod paint;
mod purpose;

#[cfg(test)]
#[path = "input_tests.rs"]
mod tests;

use crate::{INPUT_FONT_SIZE, INPUT_LINE_HEIGHT, Theme, Tone};
use buffer::{DisplayChange, Edit, EditEffect, TextBuffer, ValuePolicy};
use gpui::{
    App, Context, EventEmitter, FocusHandle, Focusable, MouseButton, MouseDownEvent, Pixels, Role,
    SharedString, Window, div, prelude::*, px,
};
use paint::{ScrollRequest, Viewport};
use std::ops::Range;

pub enum InputEvent {
    /// The committed value changed, including when the IME accepts the displayed draft.
    ValueChanged,
    /// Only the editable text changed. Live search can follow it without submitting it.
    DraftChanged,
    /// Plain text was accepted, even if it replaced an identical selection.
    Pasted,
    Submit,
}

#[must_use]
pub struct Input {
    focus: FocusHandle,
    buffer: TextBuffer,
    purpose: purpose::Purpose,
    label: SharedString,
    placeholder: SharedString,
    accent: Option<Tone>,
    viewport: Option<Viewport>,
    scroll: Pixels,
    scroll_request: ScrollRequest,
    selecting: bool,
    disabled: bool,
}

impl EventEmitter<InputEvent> for Input {}
impl Focusable for Input {
    fn focus_handle(&self, _: &App) -> FocusHandle {
        self.focus.clone()
    }
}

impl Input {
    pub fn new(label: impl Into<SharedString>, cx: &mut Context<Self>) -> Self {
        Self {
            // GPUI ignores `.tab_index`/`.tab_stop` on divs that track an explicit FocusHandle,
            // so tab-order participation must be configured directly on the handle.
            focus: cx.focus_handle().tab_stop(true).tab_index(0),
            buffer: TextBuffer::default(),
            purpose: purpose::Purpose::Text,
            // The accessible name remains available when the field needs no hint.
            label: label.into(),
            placeholder: SharedString::default(),
            accent: None,
            viewport: None,
            scroll: px(0.),
            scroll_request: ScrollRequest::Minimal,
            selecting: false,
            disabled: false,
        }
    }
    pub fn placeholder(mut self, text: impl Into<SharedString>) -> Self {
        self.placeholder = text.into();
        self
    }
    pub const fn accent(mut self, tone: Tone) -> Self {
        self.accent = Some(tone);
        self
    }
    fn accent_color(&self, theme: Theme) -> gpui::Hsla {
        self.accent
            .map_or_else(|| theme.accent_text(), |tone| tone.text(theme))
    }
    fn selection_color(&self, theme: Theme) -> gpui::Hsla {
        self.accent.map_or_else(
            || theme.selection(),
            |tone| tone.accent(theme).opacity(0.35),
        )
    }
    /// Ignore outer whitespace when reading and comparing committed values.
    pub const fn trimmed(mut self) -> Self {
        self.buffer.policy = ValuePolicy::Trimmed;
        self
    }

    /// The text as displayed, including any unconfirmed IME candidate.
    pub fn editing_text(&self) -> &str {
        self.buffer.text()
    }

    /// Form value after applying the field's whitespace policy, excluding IME drafts.
    pub fn value(&self) -> &str {
        self.buffer.value()
    }

    pub fn set_value(&mut self, value: impl AsRef<str>, cx: &mut Context<Self>) {
        self.selecting = false;
        let effect =
            self.buffer
                .replace(0..self.editing_text().len(), value.as_ref(), Edit::Commit);
        if effect.display != DisplayChange::None {
            self.scroll = px(0.);
        }
        self.publish(effect, cx);
    }

    pub fn set_labels(
        &mut self,
        label: impl Into<SharedString>,
        placeholder: impl Into<SharedString>,
        cx: &mut Context<Self>,
    ) {
        // Presentation changes must preserve the user's value, selection and IME composition.
        self.label = label.into();
        self.placeholder = placeholder.into();
        cx.notify();
    }
    pub const fn is_disabled(&self) -> bool {
        self.disabled
    }
    pub fn set_disabled(&mut self, disabled: bool, cx: &mut Context<Self>) {
        if self.disabled == disabled {
            return;
        }
        self.disabled = disabled;
        self.focus = self.focus.clone().tab_stop(!disabled);
        if disabled {
            // Drop transient drag and IME composition state so locking never leaves dangling edits.
            self.selecting = false;
            if let Some(effect) = self.buffer.cancel_composition() {
                self.publish(effect, cx);
            }
            self.buffer.move_cursor(self.buffer.cursor(), false);
        }
        cx.notify();
    }
    pub fn focus(&self, window: &mut Window, cx: &mut App) {
        if !self.disabled {
            window.focus(&self.focus, cx);
        }
    }
    fn publish(&mut self, effect: EditEffect, cx: &mut Context<Self>) {
        if effect.display == DisplayChange::Text
            && let Some(viewport) = &mut self.viewport
        {
            viewport.invalidate_text();
        }
        if effect.value_changed {
            cx.emit(InputEvent::ValueChanged);
        } else if effect.display == DisplayChange::Text {
            cx.emit(InputEvent::DraftChanged);
        }
        if effect.display != DisplayChange::None {
            self.scroll_request = ScrollRequest::RevealContext;
            cx.notify();
        }
    }

    fn edited(&mut self, effect: EditEffect, window: &Window, cx: &mut Context<Self>) {
        self.publish(effect, cx);
        match effect.display {
            DisplayChange::Text | DisplayChange::Mark => {
                window.notify_text_input_changed(&self.focus);
            }
            DisplayChange::Selection => window.notify_text_selection_changed(&self.focus),
            DisplayChange::None => {}
        }
    }

    fn replace(
        &mut self,
        range: Range<usize>,
        text: &str,
        window: &Window,
        cx: &mut Context<Self>,
    ) {
        let effect = self.buffer.replace(range, text, Edit::Commit);
        self.edited(effect, window, cx);
    }

    fn finish_composition(&mut self, window: &Window, cx: &mut Context<Self>) {
        if let Some(effect) = self.buffer.unmark() {
            self.edited(effect, window, cx);
        }
    }

    fn selection_changed(
        &mut self,
        request: ScrollRequest,
        window: &Window,
        cx: &mut Context<Self>,
    ) {
        self.scroll_request = request;
        window.notify_text_selection_changed(&self.focus);
        cx.notify();
    }

    fn on_mouse_down(
        &mut self,
        event: &MouseDownEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        window.focus(&self.focus, cx);
        self.finish_composition(window, cx);
        if event.click_count >= 2 {
            self.buffer.select_all();
            // Do not start a drag selection after select-all, or slight pointer
            // jitter before mouse-up would immediately collapse the selection.
            self.selecting = false;
        } else {
            let index = self.index_at(event.position, window, paint::HitTest::WithinBounds);
            self.buffer.move_cursor(index, event.modifiers.shift);
            self.selecting = true;
        }
        self.selection_changed(ScrollRequest::Minimal, window, cx);
    }
    fn extend_drag(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if !self.selecting || !self.focus.is_focused(window) || !window.is_window_active() {
            return;
        }
        let next = self.index_at(window.mouse_position(), window, paint::HitTest::Drag);
        if next == self.buffer.cursor() {
            return;
        }
        self.buffer.move_cursor(next, true);
        self.selection_changed(ScrollRequest::Minimal, window, cx);
    }
}

impl Render for Input {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let theme = Theme::current(window, cx);
        let focus_color = self.accent_color(theme);
        div()
            .id("input")
            .role(Role::TextInput)
            .aria_label(self.label.clone())
            .aria_placeholder(self.placeholder.clone())
            .aria_value(self.display_value())
            .w_full()
            .min_w_0()
            .h(px(52.))
            .px(px(12.))
            .py(px(12.))
            .bg(if self.disabled {
                theme.inset()
            } else {
                theme.surface()
            })
            .rounded(px(10.))
            .border_1()
            .border_color(theme.border())
            .text_size(px(INPUT_FONT_SIZE))
            .text_color(if self.disabled {
                theme.muted_text()
            } else {
                theme.text()
            })
            .line_height(px(INPUT_LINE_HEIGHT))
            .overflow_hidden()
            .when(self.disabled, |el| el.opacity(0.7).cursor_not_allowed())
            .when(!self.disabled, |el| {
                el.track_focus(&self.focus)
                    .cursor_text()
                    .focus(|s| s.border_color(focus_color))
                    .on_key_down(cx.listener(Self::key))
                    .on_mouse_down(MouseButton::Left, cx.listener(Self::on_mouse_down))
                    .on_mouse_up(
                        MouseButton::Left,
                        cx.listener(|this, _, _, _| this.selecting = false),
                    )
                    .on_mouse_up_out(
                        MouseButton::Left,
                        cx.listener(|this, _, window, cx| {
                            // A fast drag can finish before GPUI paints the pressed state.
                            this.extend_drag(window, cx);
                            this.selecting = false;
                        }),
                    )
            })
            .child(paint::text_canvas(cx.entity()))
    }
}
