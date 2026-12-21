use super::{Input, purpose::Purpose};
use unicode_segmentation::UnicodeSegmentation;

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Direction {
    Backward,
    Forward,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum MoveUnit {
    Grapheme,
    Word,
    Line,
}

impl Input {
    pub(super) fn boundary(&self, direction: Direction, unit: MoveUnit) -> usize {
        // Masked fields must not reveal punctuation or whitespace through word jumps.
        let unit = if self.purpose == Purpose::Password && unit == MoveUnit::Word {
            MoveUnit::Line
        } else {
            unit
        };
        let text = self.value();
        let cursor = self.buffer.cursor();
        match (direction, unit) {
            (Direction::Backward, MoveUnit::Grapheme) => previous_grapheme(text, cursor),
            (Direction::Forward, MoveUnit::Grapheme) => next_grapheme(text, cursor),
            (Direction::Backward, MoveUnit::Word) => previous_word(text, cursor),
            (Direction::Forward, MoveUnit::Word) => next_word(text, cursor),
            (Direction::Backward, MoveUnit::Line) => 0,
            (Direction::Forward, MoveUnit::Line) => text.len(),
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum TokenClass {
    Whitespace,
    Word,
    Punctuation,
}

fn classify_grapheme(grapheme: &str) -> TokenClass {
    let mut chars = grapheme.chars();
    let Some(first) = chars.next() else {
        return TokenClass::Whitespace;
    };
    if grapheme.chars().all(char::is_whitespace) {
        TokenClass::Whitespace
    } else if first.is_alphanumeric() || first == '_' {
        TokenClass::Word
    } else {
        TokenClass::Punctuation
    }
}

fn previous_grapheme(text: &str, cursor: usize) -> usize {
    text[..cursor]
        .grapheme_indices(true)
        .next_back()
        .map_or(0, |(index, _)| index)
}

fn next_grapheme(text: &str, cursor: usize) -> usize {
    text[cursor..]
        .grapheme_indices(true)
        .nth(1)
        .map_or(text.len(), |(index, _)| cursor + index)
}

/// Walks backward over trailing whitespace and then one contiguous token run
/// (word or punctuation) so URL segments, domains, and prose stop cleanly.
pub(super) fn previous_word(text: &str, cursor: usize) -> usize {
    let mut iter = text[..cursor].grapheme_indices(true).rev().peekable();
    while iter
        .peek()
        .is_some_and(|(_, grapheme)| classify_grapheme(grapheme) == TokenClass::Whitespace)
    {
        iter.next();
    }
    let Some((mut boundary, first)) = iter.next() else {
        return 0;
    };
    let target = classify_grapheme(first);
    for (index, grapheme) in iter {
        if classify_grapheme(grapheme) != target {
            break;
        }
        boundary = index;
    }
    boundary
}

/// Forward motion lands at the end of the next token. Backward motion lands
/// at its start, so the two directions skip opposite sides of a whitespace gap.
pub(super) fn next_word(text: &str, cursor: usize) -> usize {
    let mut iter = text[cursor..].grapheme_indices(true).peekable();
    while iter
        .peek()
        .is_some_and(|(_, grapheme)| classify_grapheme(grapheme) == TokenClass::Whitespace)
    {
        iter.next();
    }
    let Some((first_index, first)) = iter.next() else {
        return text.len();
    };
    let target = classify_grapheme(first);
    let mut end = cursor + first_index + first.len();
    for (index, grapheme) in iter {
        if classify_grapheme(grapheme) != target {
            break;
        }
        end = cursor + index + grapheme.len();
    }
    end
}
