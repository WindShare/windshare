use super::{
    Bounds, Context, EntityInputHandler, Input, InputEvent, Pixels, Point, Range, UTF16Selection,
    Window, paint::ScrollRequest, point, sanitize_single_line,
};

impl EntityInputHandler for Input {
    fn text_for_range(
        &mut self,
        range: Range<usize>,
        actual: &mut Option<Range<usize>>,
        _: &mut Window,
        _: &mut Context<Self>,
    ) -> Option<String> {
        let bytes = self.byte_range(range);
        *actual = Some(self.utf16_range(bytes.clone()));
        Some(match self.purpose {
            super::purpose::Purpose::Text => self.value[bytes].to_owned(),
            // Native IME and accessibility queries keep UTF-16 coordinates without
            // receiving the password as surrounding text.
            super::purpose::Purpose::Password => {
                "?".repeat(self.value[bytes].encode_utf16().count())
            }
        })
    }
    fn selected_text_range(
        &mut self,
        _: bool,
        _: &mut Window,
        _: &mut Context<Self>,
    ) -> Option<UTF16Selection> {
        Some(UTF16Selection {
            range: self.utf16_range(self.selection()),
            reversed: self.cursor < self.anchor,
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
        let bytes = self.byte_range(range);
        self.anchor = bytes.start;
        self.cursor = bytes.end;
        self.scroll_request = ScrollRequest::RevealContext;
        window.notify_text_selection_changed(&self.focus);
        cx.notify();
    }
    fn text_length_utf16(&mut self, _: &mut Window, _: &mut Context<Self>) -> Option<usize> {
        Some(self.value.encode_utf16().count())
    }
    fn marked_text_range(&self, _: &mut Window, _: &mut Context<Self>) -> Option<Range<usize>> {
        self.marked.clone().map(|r| self.utf16_range(r))
    }
    fn unmark_text(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.disabled {
            return;
        }
        self.marked = None;
        window.notify_text_input_changed(&self.focus);
        cx.notify();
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
        let bytes = range
            .map(|r| self.byte_range(r))
            .or_else(|| self.marked.clone())
            .unwrap_or_else(|| self.selection());
        self.replace(bytes, text, window, cx);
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
        let bytes = range
            .map(|r| self.byte_range(r))
            .or_else(|| self.marked.clone())
            .unwrap_or_else(|| self.selection());
        let start = bytes.start;
        let clean = sanitize_single_line(text.to_owned());
        self.value.replace_range(bytes, &clean);
        let end = start + clean.len();
        self.marked = (!clean.is_empty()).then_some(start..end);
        if let Some(selection) = selection {
            let origin = self.to_utf16(start);
            let units = clean.encode_utf16().count();
            self.anchor = self.byte_offset(origin + selection.start.min(units));
            self.cursor = self.byte_offset(origin + selection.end.min(units));
        } else {
            self.anchor = end;
            self.cursor = end;
        }
        self.scroll_request = ScrollRequest::RevealContext;
        window.notify_text_input_changed(&self.focus);
        cx.emit(InputEvent::Changed);
        cx.notify();
    }
    fn bounds_for_range(
        &mut self,
        range: Range<usize>,
        bounds: Bounds<Pixels>,
        _: &mut Window,
        _: &mut Context<Self>,
    ) -> Option<Bounds<Pixels>> {
        if self.value.is_empty() {
            // An empty input shapes its placeholder text, so anchor IME popups at
            // the content origin instead of comparing against placeholder layout.
            return Some(Bounds::from_corners(
                bounds.origin,
                point(bounds.left(), bounds.bottom()),
            ));
        }
        let line = self.layout.as_ref()?;
        if line.text.as_ref() != self.display_value() {
            return None;
        }
        let bytes = self.byte_range(range);
        let start_x = (bounds.left() + line.x_for_index(self.display_offset(bytes.start))
            - self.scroll)
            .clamp(bounds.left(), bounds.right());
        let end_x = (bounds.left() + line.x_for_index(self.display_offset(bytes.end))
            - self.scroll)
            .clamp(bounds.left(), bounds.right());
        Some(Bounds::from_corners(
            point(start_x, bounds.top()),
            point(end_x, bounds.bottom()),
        ))
    }
    fn character_index_for_point(
        &mut self,
        point: Point<Pixels>,
        _: &mut Window,
        _: &mut Context<Self>,
    ) -> Option<usize> {
        if self.value.is_empty() {
            return Some(0);
        }
        let line = self.layout.as_ref()?;
        if line.text.as_ref() != self.display_value() {
            return None;
        }
        Some(self.to_utf16(self.index_at(point, true)))
    }
}
