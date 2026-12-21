use std::{borrow::Cow, ops::Range};

#[derive(Default)]
pub(super) struct TextBuffer {
    value: String,
    anchor: usize,
    cursor: usize,
    marked: Option<Range<usize>>,
}

pub(super) enum Edit {
    Commit,
    Preedit {
        selection_utf16: Option<Range<usize>>,
    },
}

#[derive(Debug, PartialEq, Eq)]
pub(super) enum EditEffect {
    Unchanged,
    Selection,
    Composition,
    Content,
}

fn single_line(raw: &str) -> Cow<'_, str> {
    if raw.contains(['\r', '\n']) {
        Cow::Owned(raw.replace(['\r', '\n'], " "))
    } else {
        Cow::Borrowed(raw)
    }
}

fn byte_offset(text: &str, offset: usize) -> usize {
    let mut units = 0;
    for (index, ch) in text.char_indices() {
        units += ch.len_utf16();
        if units > offset {
            return index;
        }
    }
    text.len()
}

impl TextBuffer {
    pub(super) fn value(&self) -> &str {
        &self.value
    }

    pub(super) fn selection(&self) -> Range<usize> {
        self.anchor.min(self.cursor)..self.anchor.max(self.cursor)
    }

    pub(super) const fn cursor(&self) -> usize {
        self.cursor
    }

    pub(super) fn marked(&self) -> Option<Range<usize>> {
        self.marked.clone()
    }

    pub(super) const fn unmark(&mut self) {
        self.marked = None;
    }

    pub(super) fn move_cursor(&mut self, target: usize, extend: bool) {
        debug_assert!(self.value.is_char_boundary(target));
        self.unmark();
        self.cursor = target;
        if !extend {
            self.anchor = target;
        }
    }

    pub(super) fn select_all(&mut self) {
        self.anchor = 0;
        self.move_cursor(self.value.len(), true);
    }

    pub(super) fn set_selection_utf16(&mut self, range: Range<usize>) {
        // A native selection update can be part of a composition in progress.
        let bytes = self.byte_range(range);
        self.anchor = bytes.start;
        self.cursor = bytes.end;
    }

    pub(super) fn to_utf16(&self, offset: usize) -> usize {
        self.value[..offset].encode_utf16().count()
    }

    pub(super) fn utf16_range(&self, range: Range<usize>) -> Range<usize> {
        self.to_utf16(range.start)..self.to_utf16(range.end)
    }

    pub(super) fn byte_range(&self, range: Range<usize>) -> Range<usize> {
        byte_offset(&self.value, range.start)..byte_offset(&self.value, range.end)
    }

    pub(super) fn replacement_range(&self, range_utf16: Option<Range<usize>>) -> Range<usize> {
        range_utf16
            .map(|range| self.byte_range(range))
            .or_else(|| self.marked.clone())
            .unwrap_or_else(|| self.selection())
    }

    pub(super) fn replace(&mut self, range: Range<usize>, text: &str, edit: Edit) -> EditEffect {
        let text = single_line(text);
        let start = range.start;
        let end = start + text.len();
        let changed = &self.value[range.clone()] != text.as_ref();
        if changed {
            self.value.replace_range(range, &text);
        }

        // IME selection offsets are relative to the preedit, even when the value
        // contains supplementary characters before or after the replacement.
        let (marked, selection) = match edit {
            Edit::Commit => (None, end..end),
            Edit::Preedit { selection_utf16 } => {
                let selection = selection_utf16.map_or(end..end, |range| {
                    start + byte_offset(&text, range.start)..start + byte_offset(&text, range.end)
                });
                ((!text.is_empty()).then_some(start..end), selection)
            }
        };

        // Identical text can still finish composition or collapse a selection.
        // Only content changes invalidate downstream state such as a separate key.
        let effect = if changed {
            EditEffect::Content
        } else if self.marked != marked {
            EditEffect::Composition
        } else if self.anchor != selection.start || self.cursor != selection.end {
            EditEffect::Selection
        } else {
            EditEffect::Unchanged
        };
        self.marked = marked;
        self.anchor = selection.start;
        self.cursor = selection.end;
        effect
    }
}
