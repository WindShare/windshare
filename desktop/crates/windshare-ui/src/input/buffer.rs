use std::{borrow::Cow, ops::Range};

#[derive(Default)]
pub(super) struct TextBuffer {
    text: String,
    anchor: usize,
    cursor: usize,
    composition: Option<Composition>,
    pub(super) policy: ValuePolicy,
}

// Only an active IME session needs a snapshot. Native replacements and selections
// refer to the current draft, whereas form submissions must see the original value.
struct Composition {
    original: String,
    anchor: usize,
    cursor: usize,
    marked: Range<usize>,
}

#[derive(Default, Clone, Copy)]
pub(super) enum ValuePolicy {
    #[default]
    Verbatim,
    Trimmed,
}

impl ValuePolicy {
    fn value(self, text: &str) -> &str {
        match self {
            Self::Verbatim => text,
            Self::Trimmed => text.trim(),
        }
    }

    fn changes(self, text: &str, range: Range<usize>, inserted: &str) -> bool {
        if matches!(self, Self::Verbatim) {
            return text[range] != *inserted;
        }
        // Whitespace is significant wherever the unchanged surroundings contain
        // text on both sides. Compare only the edited span without copying links.
        let leading = text[..range.start].trim().is_empty();
        let trailing = text[range.end..].trim().is_empty();
        let normalize = match (leading, trailing) {
            (true, true) => str::trim,
            (true, false) => str::trim_start,
            (false, true) => str::trim_end,
            (false, false) => return text[range] != *inserted,
        };
        normalize(&text[range]) != normalize(inserted)
    }
}

pub(super) enum Edit {
    Commit,
    Preedit {
        selection_utf16: Option<Range<usize>>,
    },
}

#[derive(Debug, PartialEq, Eq, Clone, Copy)]
pub(super) enum DisplayChange {
    None,
    Selection,
    Mark,
    Text,
}

// Committing the displayed candidate can change only the form value. Conversely,
// cancelling a composition can change all the glyphs without changing the value.
#[derive(Debug, PartialEq, Eq, Clone, Copy)]
pub(super) struct EditEffect {
    pub(super) display: DisplayChange,
    pub(super) value_changed: bool,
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
        self.policy.value(
            self.composition
                .as_ref()
                .map_or(&self.text, |ime| &ime.original),
        )
    }

    pub(super) fn text(&self) -> &str {
        &self.text
    }

    pub(super) fn selection(&self) -> Range<usize> {
        self.anchor.min(self.cursor)..self.anchor.max(self.cursor)
    }

    pub(super) const fn cursor(&self) -> usize {
        self.cursor
    }

    pub(super) fn marked(&self) -> Option<Range<usize>> {
        self.composition.as_ref().map(|ime| ime.marked.clone())
    }

    pub(super) fn unmark(&mut self) -> Option<EditEffect> {
        let ime = self.composition.take()?;
        Some(EditEffect {
            display: DisplayChange::Mark,
            value_changed: self.policy.value(&ime.original) != self.value(),
        })
    }

    pub(super) fn cancel_composition(&mut self) -> Option<EditEffect> {
        let ime = self.composition.take()?;
        let display = if self.text == ime.original {
            DisplayChange::Mark
        } else {
            DisplayChange::Text
        };
        self.text = ime.original;
        self.anchor = ime.anchor;
        self.cursor = ime.cursor;
        Some(EditEffect {
            display,
            value_changed: false,
        })
    }

    pub(super) fn move_cursor(&mut self, target: usize, extend: bool) {
        debug_assert!(self.text.is_char_boundary(target));
        self.cursor = target;
        if !extend {
            self.anchor = target;
        }
    }

    pub(super) fn select_all(&mut self) {
        self.anchor = 0;
        self.move_cursor(self.text.len(), true);
    }

    pub(super) fn set_selection_utf16(&mut self, range: Range<usize>) {
        // A native selection update can be part of a composition in progress.
        let bytes = self.byte_range(range);
        self.anchor = bytes.start;
        self.cursor = bytes.end;
    }

    pub(super) fn to_utf16(&self, offset: usize) -> usize {
        self.text[..offset].encode_utf16().count()
    }

    pub(super) fn utf16_range(&self, range: Range<usize>) -> Range<usize> {
        self.to_utf16(range.start)..self.to_utf16(range.end)
    }

    pub(super) fn byte_range(&self, range: Range<usize>) -> Range<usize> {
        byte_offset(&self.text, range.start)..byte_offset(&self.text, range.end)
    }

    pub(super) fn replacement_range(&self, range_utf16: Option<Range<usize>>) -> Range<usize> {
        range_utf16
            .map(|range| self.byte_range(range))
            .or_else(|| self.marked())
            .unwrap_or_else(|| self.selection())
    }

    pub(super) fn native_edit(
        &mut self,
        range_utf16: Option<Range<usize>>,
        text: &str,
        edit: Edit,
    ) -> EditEffect {
        let range = self.replacement_range(range_utf16);
        // GPUI delivers cancellation as an empty replacement of the marked range
        // (implicit on Windows, explicit on Linux). Ordinary deletes still commit.
        if text.is_empty()
            && self.marked().as_ref() == Some(&range)
            && let Some(effect) = self.cancel_composition()
        {
            return effect;
        }
        if text.is_empty() && matches!(edit, Edit::Preedit { .. }) {
            return EditEffect {
                display: DisplayChange::None,
                value_changed: false,
            };
        }
        self.replace(range, text, edit)
    }

    pub(super) fn replace(&mut self, range: Range<usize>, text: &str, edit: Edit) -> EditEffect {
        let text = single_line(text);
        let start = range.start;
        let end = start + text.len();
        let changed = &self.text[range.clone()] != text.as_ref();
        let previous_mark = self.marked();
        let committing = matches!(edit, Edit::Commit);
        let selection = match edit {
            Edit::Commit => end..end,
            Edit::Preedit { selection_utf16 } => {
                self.composition
                    .get_or_insert_with(|| Composition {
                        original: self.text.clone(),
                        anchor: self.anchor,
                        cursor: self.cursor,
                        marked: start..end,
                    })
                    .marked = start..end;
                // Native offsets are relative to the candidate, not the whole line.
                selection_utf16.map_or(end..end, |range| {
                    start + byte_offset(&text, range.start)..start + byte_offset(&text, range.end)
                })
            }
        };

        let mut value_changed = changed
            && self.composition.is_none()
            && self.policy.changes(&self.text, range.clone(), &text);
        if changed {
            self.text.replace_range(range, &text);
        }
        if committing && let Some(effect) = self.unmark() {
            value_changed = effect.value_changed;
        }
        let display = if changed {
            DisplayChange::Text
        } else if previous_mark != self.marked() {
            DisplayChange::Mark
        } else if self.anchor != selection.start || self.cursor != selection.end {
            DisplayChange::Selection
        } else {
            DisplayChange::None
        };
        self.anchor = selection.start;
        self.cursor = selection.end;
        EditEffect {
            display,
            value_changed,
        }
    }
}
