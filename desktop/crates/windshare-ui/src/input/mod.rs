mod editing;
mod navigation;
mod paint;
mod purpose;

#[cfg(test)]
#[path = "input_tests.rs"]
mod tests;

fn sanitize_single_line(raw: String) -> String {
    if raw.contains(['\r', '\n']) {
        raw.replace(['\r', '\n'], " ")
    } else {
        raw
    }
}

use crate::{INPUT_FONT_SIZE, INPUT_LINE_HEIGHT, Theme, Tone};
use gpui::{
    App, Bounds, ClipboardItem, ContentMask, ElementInputHandler, Entity, EntityInputHandler,
    EventEmitter, FocusHandle, Focusable, KeyDownEvent, Keystroke, MouseButton, MouseDownEvent,
    MouseMoveEvent, Pixels, Point, Role, ShapedLine, SharedString, TextAlign, TextRun,
    UTF16Selection, Window, canvas, div, fill, point, prelude::*, px, size,
};
use paint::ScrollRequest;
use std::ops::Range;

#[derive(Clone, Copy)]
pub enum InputEvent {
    Changed,
    Submit,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum MoveUnit {
    Grapheme,
    Word,
    Line,
}

#[must_use]
pub struct Input {
    focus: FocusHandle,
    value: String,
    purpose: purpose::Purpose,
    label: SharedString,
    placeholder: SharedString,
    accent: Option<Tone>,
    anchor: usize,
    cursor: usize,
    marked: Option<Range<usize>>,
    layout: Option<ShapedLine>,
    bounds: Option<Bounds<Pixels>>,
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
            value: String::new(),
            purpose: purpose::Purpose::Text,
            // The accessible name remains available when the field needs no hint.
            label: label.into(),
            placeholder: SharedString::default(),
            accent: None,
            anchor: 0,
            cursor: 0,
            marked: None,
            layout: None,
            bounds: None,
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
    pub fn value(&self) -> &str {
        &self.value
    }
    pub fn set_value(&mut self, value: impl Into<String>, cx: &mut Context<Self>) {
        // Single-line inputs must never retain CR/LF control characters regardless of
        // whether text arrived via keyboard paste (`replace`) or programmatic set.
        self.value = sanitize_single_line(value.into());
        self.cursor = self.value.len();
        self.anchor = self.cursor;
        self.marked = None;
        self.scroll = px(0.);
        self.scroll_request = ScrollRequest::RevealContext;
        cx.emit(InputEvent::Changed);
        cx.notify();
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
            self.marked = None;
            self.anchor = self.cursor;
        }
        cx.notify();
    }
    pub fn focus(&self, window: &mut Window, cx: &mut App) {
        if !self.disabled {
            window.focus(&self.focus, cx);
        }
    }
    fn selection(&self) -> Range<usize> {
        self.anchor.min(self.cursor)..self.anchor.max(self.cursor)
    }
    fn to_utf16(&self, offset: usize) -> usize {
        self.value[..offset].encode_utf16().count()
    }
    fn byte_offset(&self, offset: usize) -> usize {
        let mut units = 0;
        for (index, ch) in self.value.char_indices() {
            if units + ch.len_utf16() > offset {
                return index;
            }
            units += ch.len_utf16();
        }
        self.value.len()
    }
    fn utf16_range(&self, range: Range<usize>) -> Range<usize> {
        self.to_utf16(range.start)..self.to_utf16(range.end)
    }
    fn byte_range(&self, range: Range<usize>) -> Range<usize> {
        self.byte_offset(range.start)..self.byte_offset(range.end)
    }
    fn replace(
        &mut self,
        range: Range<usize>,
        text: &str,
        window: &Window,
        cx: &mut Context<Self>,
    ) {
        let text = sanitize_single_line(text.to_owned());
        self.value.replace_range(range.clone(), &text);
        self.cursor = range.start + text.len();
        self.anchor = self.cursor;
        self.marked = None;
        self.scroll_request = ScrollRequest::RevealContext;
        window.notify_text_input_changed(&self.focus);
        cx.emit(InputEvent::Changed);
        cx.notify();
    }
    fn backward_boundary(&self, unit: MoveUnit) -> usize {
        match unit {
            MoveUnit::Grapheme => navigation::previous_grapheme(&self.value, self.cursor),
            // Password fields must not expose punctuation or whitespace structure via word jumps.
            MoveUnit::Word if self.purpose == purpose::Purpose::Password => 0,
            MoveUnit::Word => navigation::previous_word(&self.value, self.cursor),
            MoveUnit::Line => 0,
        }
    }
    fn forward_boundary(&self, unit: MoveUnit) -> usize {
        match unit {
            MoveUnit::Grapheme => navigation::next_grapheme(&self.value, self.cursor),
            MoveUnit::Word if self.purpose == purpose::Purpose::Password => self.value.len(),
            MoveUnit::Word => navigation::next_word(&self.value, self.cursor),
            MoveUnit::Line => self.value.len(),
        }
    }
    fn index_at(&self, position: Point<Pixels>, clamp_to_bounds: bool) -> usize {
        match (&self.layout, self.bounds) {
            (Some(line), Some(bounds)) if !self.value.is_empty() => {
                let x = if clamp_to_bounds {
                    position.x.clamp(bounds.left(), bounds.right())
                } else {
                    position.x
                };
                self.value_offset(line.closest_index_for_x(x - bounds.left() + self.scroll))
            }
            _ => 0,
        }
    }
    const fn move_cursor(&mut self, target: usize, extend_selection: bool) {
        self.cursor = target;
        if !extend_selection {
            self.anchor = target;
        }
        self.marked = None;
        self.scroll_request = ScrollRequest::RevealContext;
    }
    fn handle_command_key(
        &mut self,
        key: &Keystroke,
        range: Range<usize>,
        window: &Window,
        cx: &mut Context<Self>,
    ) -> bool {
        if key.modifiers.shift {
            return false;
        }
        match key.key.as_str() {
            "a" => {
                self.anchor = 0;
                self.cursor = self.value.len();
                self.marked = None;
                self.scroll_request = ScrollRequest::RevealContext;
                true
            }
            "c" | "x" => {
                if !range.is_empty() && self.purpose == purpose::Purpose::Text {
                    cx.write_to_clipboard(ClipboardItem::new_string(
                        self.value[range.clone()].into(),
                    ));
                    if key.key == "x" {
                        self.replace(range, "", window, cx);
                    }
                }
                true
            }
            "v" => {
                if let Some(text) = cx.read_from_clipboard().and_then(|item| item.text()) {
                    self.replace(range, &text, window, cx);
                }
                true
            }
            _ => false,
        }
    }
    fn key(&mut self, event: &KeyDownEvent, window: &mut Window, cx: &mut Context<Self>) {
        if self.disabled {
            return;
        }
        let key = &event.keystroke;
        // Guard against AltGr on Windows/Linux (reported as Control + Alt).
        let command = (key.modifiers.control || key.modifiers.platform) && !key.modifiers.alt;
        let word_mod = if cfg!(target_os = "macos") {
            key.modifiers.alt && !key.modifiers.control && !key.modifiers.platform
        } else {
            key.modifiers.control && !key.modifiers.alt && !key.modifiers.platform
        };
        let line_mod = cfg!(target_os = "macos")
            && key.modifiers.platform
            && !key.modifiers.control
            && !key.modifiers.alt;
        let plain = !key.modifiers.control && !key.modifiers.alt && !key.modifiers.platform;
        let range = self.selection();

        if command && self.handle_command_key(key, range.clone(), window, cx) {
            cx.stop_propagation();
            window.notify_text_selection_changed(&self.focus);
            cx.notify();
            return;
        }

        let unit = if line_mod {
            Some(MoveUnit::Line)
        } else if word_mod {
            Some(MoveUnit::Word)
        } else if plain {
            Some(MoveUnit::Grapheme)
        } else {
            None
        };

        match (key.key.as_str(), unit) {
            ("left", Some(unit)) => {
                let target =
                    if unit == MoveUnit::Grapheme && !key.modifiers.shift && !range.is_empty() {
                        range.start
                    } else {
                        self.backward_boundary(unit)
                    };
                self.move_cursor(target, key.modifiers.shift);
            }
            ("right", Some(unit)) => {
                let target =
                    if unit == MoveUnit::Grapheme && !key.modifiers.shift && !range.is_empty() {
                        range.end
                    } else {
                        self.forward_boundary(unit)
                    };
                self.move_cursor(target, key.modifiers.shift);
            }
            ("home", _) if !key.modifiers.alt => self.move_cursor(0, key.modifiers.shift),
            ("end", _) if !key.modifiers.alt => {
                self.move_cursor(self.value.len(), key.modifiers.shift);
            }
            ("backspace", Some(unit)) => {
                let delete = if range.is_empty() {
                    self.backward_boundary(unit)..self.cursor
                } else {
                    range
                };
                self.replace(delete, "", window, cx);
            }
            ("delete", Some(unit)) => {
                let delete = if range.is_empty() {
                    self.cursor..self.forward_boundary(unit)
                } else {
                    range
                };
                self.replace(delete, "", window, cx);
            }
            ("enter", Some(MoveUnit::Grapheme))
                if !key.modifiers.shift && self.marked.is_none() =>
            {
                cx.emit(InputEvent::Submit);
            }
            _ => return,
        }
        cx.stop_propagation();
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
        self.marked = None;
        self.scroll_request = ScrollRequest::Minimal;
        if event.click_count >= 2 {
            self.anchor = 0;
            self.cursor = self.value.len();
            // Do not start a drag selection after select-all, or slight pointer
            // jitter before mouse-up would immediately collapse the selection.
            self.selecting = false;
        } else {
            let index = self.index_at(event.position, true);
            self.cursor = index;
            if !event.modifiers.shift {
                self.anchor = index;
            }
            self.selecting = true;
        }
        window.notify_text_selection_changed(&self.focus);
        cx.notify();
    }
    fn on_mouse_move(
        &mut self,
        event: &MouseMoveEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !self.selecting {
            return;
        }
        let next = self.index_at(event.position, false);
        if next == self.cursor {
            return;
        }
        self.cursor = next;
        self.scroll_request = ScrollRequest::Minimal;
        window.notify_text_selection_changed(&self.focus);
        cx.notify();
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
                    .on_mouse_move(cx.listener(Self::on_mouse_move))
                    .on_mouse_up(
                        MouseButton::Left,
                        cx.listener(|this, _, _, _| this.selecting = false),
                    )
                    .on_mouse_up_out(
                        MouseButton::Left,
                        cx.listener(|this, _, _, _| this.selecting = false),
                    )
            })
            .child(paint::text_canvas(cx.entity()))
    }
}
