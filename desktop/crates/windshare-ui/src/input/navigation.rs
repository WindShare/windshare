use unicode_segmentation::UnicodeSegmentation;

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

pub(super) fn previous_grapheme(text: &str, cursor: usize) -> usize {
    text[..cursor]
        .grapheme_indices(true)
        .next_back()
        .map_or(0, |(index, _)| index)
}

pub(super) fn next_grapheme(text: &str, cursor: usize) -> usize {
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

/// Walks forward over leading whitespace and then one contiguous token run,
/// mirroring [`previous_word`] so left/right word navigation lands on identical stops.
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
