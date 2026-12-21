use super::{
    Input, InputEvent,
    buffer::Edit,
    paint::{HitTest, ScrollRequest},
    purpose::Purpose,
};
use gpui::{
    Bounds, ClipboardItem, Context, EntityInputHandler, Pixels, Point, UTF16Selection, Window,
};
use std::ops::Range;

impl EntityInputHandler for Input {
    fn text_for_range(
        &mut self,
        range: Range<usize>,
        actual: &mut Option<Range<usize>>,
        _: &mut Window,
        _: &mut Context<Self>,
    ) -> Option<String> {
        let bytes = self.buffer.byte_range(range);
        *actual = Some(self.buffer.utf16_range(bytes.clone()));
        Some(match self.purpose {
            Purpose::Text => self.editing_text()[bytes].to_owned(),
            // Native IME and accessibility queries keep UTF-16 coordinates without
            // receiving the password as surrounding text.
            Purpose::Password => "?".repeat(self.editing_text()[bytes].encode_utf16().count()),
        })
    }
    fn selected_text_range(
        &mut self,
        _: bool,
        _: &mut Window,
        _: &mut Context<Self>,
    ) -> Option<UTF16Selection> {
        let selection = self.buffer.selection();
        Some(UTF16Selection {
            reversed: self.buffer.cursor() < selection.end,
            range: self.buffer.utf16_range(selection),
        })
    }
    fn set_selected_text_range(
        &mut self,
        range: Range<usize>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.disabled {
            return;
        }
        self.buffer.set_selection_utf16(range);
        self.selection_changed(ScrollRequest::RevealContext, window, cx);
    }
    fn text_length_utf16(&mut self, _: &mut Window, _: &mut Context<Self>) -> Option<usize> {
        Some(self.editing_text().encode_utf16().count())
    }
    fn marked_text_range(&self, _: &mut Window, _: &mut Context<Self>) -> Option<Range<usize>> {
        self.buffer.marked().map(|r| self.buffer.utf16_range(r))
    }
    fn unmark_text(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.disabled {
            return;
        }
        self.finish_composition(window, cx);
    }
    fn replace_text_in_range(
        &mut self,
        range: Option<Range<usize>>,
        text: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.disabled {
            return;
        }
        let effect = self.buffer.native_edit(range, text, Edit::Commit);
        self.edited(effect, window, cx);
    }
    fn replace_and_mark_text_in_range(
        &mut self,
        range: Option<Range<usize>>,
        text: &str,
        selection: Option<Range<usize>>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.disabled {
            return;
        }
        let effect = self.buffer.native_edit(
            range,
            text,
            Edit::Preedit {
                selection_utf16: selection,
            },
        );
        self.edited(effect, window, cx);
    }

    fn paste(&mut self, item: ClipboardItem, window: &mut Window, cx: &mut Context<Self>) {
        if self.disabled {
            return;
        }
        if let Some(text) = item.text().filter(|text| !text.is_empty()) {
            let range = self.buffer.replacement_range(None);
            self.replace(range, &text, window, cx);
            cx.emit(InputEvent::Pasted);
        }
    }

    fn bounds_for_range(
        &mut self,
        range: Range<usize>,
        bounds: Bounds<Pixels>,
        window: &mut Window,
        _: &mut Context<Self>,
    ) -> Option<Bounds<Pixels>> {
        let bytes = self.buffer.byte_range(range);
        Some(self.range_bounds(bytes, bounds, window))
    }
    fn character_index_for_point(
        &mut self,
        point: Point<Pixels>,
        window: &mut Window,
        _: &mut Context<Self>,
    ) -> Option<usize> {
        let index = self.index_at(point, window, HitTest::WithinBounds);
        Some(self.buffer.to_utf16(index))
    }
}
